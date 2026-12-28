package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/snapshot"
)

// Errors of a Reader. They carry no paths, so they are safe to log.
var (
	// ErrNoSnapshot means the open repository does not have this snapshot. It may
	// have been saved after the repository was opened.
	ErrNoSnapshot   = errors.New("no such snapshot")
	ErrPathNotFound = errors.New("path not found in the snapshot")
	ErrNotDirectory = errors.New("path is not a directory")
	ErrNotFile      = errors.New("path is not a file")
	ErrReadOnly     = errors.New("the repository is open for reading only")
)

// Kinds of Entry.
const (
	TypeFile    = "file"
	TypeDir     = "dir"
	TypeSymlink = "symlink"
	TypeOther   = "other"
)

// Reader looks at snapshots without restoring them. It never writes to the
// repository. It is safe for concurrent use.
type Reader struct{ k *Kopia }

// ReaderConfig configures OpenReader.
type ReaderConfig struct {
	// CacheDir holds index and format blobs (encrypted). It may be deleted at any
	// time while no Reader uses it.
	CacheDir string
	// Blocks caches parts of the other blobs in memory. It may be shared between
	// readers. Nil means a small one of its own.
	Blocks *BlockCache

	wrap func(blob.Storage) blob.Storage // for tests
}

// refuseWrites is a second line of defence behind Kopia's own read-only mode.
type refuseWrites struct{ blob.Storage }

func (refuseWrites) PutBlob(context.Context, blob.ID, blob.Bytes, blob.PutOptions) error {
	return ErrReadOnly
}
func (refuseWrites) DeleteBlob(context.Context, blob.ID) error { return ErrReadOnly }
func (refuseWrites) ExtendBlobRetention(context.Context, blob.ID, blob.ExtendOptions) error {
	return ErrReadOnly
}
func (refuseWrites) IsReadOnly() bool { return true }

// OpenReader opens an existing repository.
func OpenReader(ctx context.Context, loc Location, password string, cfg ReaderConfig) (_ *Reader, err error) {
	if password == "" {
		return nil, errors.New("repository passphrase is empty")
	}
	if err := os.MkdirAll(cfg.CacheDir, 0o700); err != nil {
		return nil, err
	}
	kcfg := Config{CacheDir: cfg.CacheDir, ReadOnly: true}
	st, err := openStorage(ctx, loc, kcfg)
	if err != nil {
		return nil, err
	}
	if s, ok := st.Storage.(*s3Blobs); ok {
		blocks := cfg.Blocks
		if blocks == nil {
			blocks = NewBlockCache(32 << 20)
		}
		st.Storage = &rangedBlobs{s3Blobs: s, blocks: blocks}
	}
	if cfg.wrap != nil {
		st.Storage = cfg.wrap(st.Storage)
	}
	st.Storage = refuseWrites{st.Storage}
	if ok, err := st.exists(ctx, "kopia.repository"); err != nil {
		return nil, err
	} else if !ok {
		return nil, ErrNoRepository
	}

	// The same steps as Kopia.Open, which cannot be given a storage.
	k := &Kopia{cfg: kcfg, st: st}
	st.id = fmt.Sprintf("%d-%d", os.Getpid(), handleCounter.Add(1))
	openStorages.Store(st.id, st)
	k.configFile = filepath.Join(cfg.CacheDir, "repo-"+st.id+".config")
	defer func() {
		if err != nil {
			k.cleanup()
		}
	}()
	ci := st.ConnectionInfo()
	b, err := json.Marshal(repo.LocalConfig{
		ClientOptions: repo.ClientOptions{Hostname: "tupley", Username: "tupley", ReadOnly: true},
		Storage:       &ci,
		Caching:       &content.CachingOptions{},
	})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(k.configFile, b, 0o600); err != nil {
		return nil, err
	}
	k.rep, err = repo.Open(ctx, k.configFile, password, &repo.Options{
		DisableRepositoryLog: true,
		DoNotWaitForUpgrade:  true,
		OnFatalError:         func(err error) { k.fatal.Store(&err) },
	})
	if errors.Is(err, repo.ErrInvalidPassword) {
		return nil, ErrBadPassword
	}
	if err != nil {
		return nil, fmt.Errorf("open repository: %w", err)
	}
	return &Reader{k}, nil
}

// Close releases the repository.
func (r *Reader) Close(ctx context.Context) error { return r.k.Close(ctx) }

func (r *Reader) root(ctx context.Context, id string) (fs.Entry, error) {
	e, _, err := r.k.root(ctx, id)
	if errors.Is(err, snapshot.ErrSnapshotNotFound) {
		return nil, ErrNoSnapshot
	}
	return e, err
}

// Entry is a file, directory or symlink in a snapshot.
type Entry struct {
	Name    string
	Type    string
	Size    int64 // of a symlink, the length of its target
	ModTime time.Time

	e fs.Entry
}

func newEntry(e fs.Entry) Entry {
	out := Entry{Name: e.Name(), Type: TypeOther, Size: e.Size(), ModTime: e.ModTime(), e: e}
	switch e.(type) {
	case fs.Directory:
		out.Type = TypeDir
	case fs.Symlink:
		out.Type = TypeSymlink
	case fs.File:
		out.Type = TypeFile
	}
	return out
}

// Stat finds one path of a snapshot. The path uses slashes; "" is the root.
// Symlinks are not followed.
func (r *Reader) Stat(ctx context.Context, id, rel string) (Entry, error) {
	e, err := r.root(ctx, id)
	if err != nil {
		return Entry{}, err
	}
	for name := range strings.SplitSeq(rel, "/") {
		if name == "" {
			continue
		}
		d, ok := e.(fs.Directory)
		if !ok {
			return Entry{}, ErrPathNotFound
		}
		if e, err = d.Child(ctx, name); errors.Is(err, fs.ErrEntryNotFound) {
			return Entry{}, ErrPathNotFound
		} else if err != nil {
			return Entry{}, err
		}
	}
	return newEntry(e), nil
}

// List returns one level of a directory, sorted by name.
func (r *Reader) List(ctx context.Context, id, rel string) ([]Entry, error) {
	e, err := r.Stat(ctx, id, rel)
	if err != nil {
		return nil, err
	}
	d, ok := e.e.(fs.Directory)
	if !ok {
		return nil, ErrNotDirectory
	}
	var out []Entry
	err = fs.IterateEntries(ctx, d, func(_ context.Context, c fs.Entry) error {
		out = append(out, newEntry(c))
		return nil
	})
	slices.SortFunc(out, func(a, b Entry) int { return strings.Compare(a.Name, b.Name) })
	return out, err
}

// Open returns the contents of a file, or the target of a symlink.
func (e Entry) Open(ctx context.Context) (io.ReadSeekCloser, error) {
	switch f := e.e.(type) {
	case fs.File:
		return f.Open(ctx)
	case fs.Symlink:
		s, err := f.Readlink(ctx)
		return nopCloser{strings.NewReader(s)}, err
	}
	return nil, ErrNotFile
}

type nopCloser struct{ io.ReadSeeker }

func (nopCloser) Close() error { return nil }

// Read returns up to limit bytes from the start.
func (e Entry) Read(ctx context.Context, limit int64) ([]byte, error) {
	r, err := e.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b := make([]byte, 0, min(limit, e.Size)+1) // one more saves a last growth
	for int64(len(b)) < limit {
		n, err := r.Read(b[len(b):min(int64(cap(b)), limit)])
		b = b[:len(b)+n]
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(b) == cap(b) {
			b = slices.Grow(b, 1)
		}
	}
	return b, nil
}

// EntryChange is one file that differs between two snapshots. Old is nil for an
// added file, New for a deleted one.
type EntryChange struct {
	Path     string
	Old, New *Entry
}

// Changes compares two snapshots like Diff, but keeps the entries, so that their
// contents can be read, and stops after limit files. more says that there are
// others. An empty fromID means "nothing". The result is sorted by path, except
// that the .git directory, which changes with every commit, comes last.
func (r *Reader) Changes(ctx context.Context, fromID, toID string, limit int) (out []EntryChange, more bool, err error) {
	var from fs.Entry
	if fromID != "" {
		if from, err = r.root(ctx, fromID); err != nil {
			return nil, false, err
		}
	}
	to, err := r.root(ctx, toID)
	if err != nil {
		return nil, false, err
	}
	w := changeWalk{limit: limit}
	err = w.walk(ctx, from, to, "")
	if errors.Is(err, errLimit) {
		return w.out, true, nil
	}
	return w.out, false, err
}

var errLimit = errors.New("limit reached")

type changeWalk struct {
	limit int
	out   []EntryChange
}

func (w *changeWalk) add(rel string, a, b fs.Entry) error {
	if len(w.out) == w.limit {
		return errLimit
	}
	c := EntryChange{Path: rel}
	if a != nil {
		e := newEntry(a)
		c.Old = &e
	}
	if b != nil {
		e := newEntry(b)
		c.New = &e
	}
	w.out = append(w.out, c)
	return nil
}

// walk follows the same rules as diff.
func (w *changeWalk) walk(ctx context.Context, a, b fs.Entry, rel string) error {
	if a != nil && b != nil && a.Mode() == b.Mode() && objectID(a) == objectID(b) {
		return nil
	}
	ad, aIsDir := a.(fs.Directory)
	bd, bIsDir := b.(fs.Directory)
	if a != nil && b != nil && aIsDir != bIsDir {
		if err := w.walk(ctx, a, nil, rel); err != nil {
			return err
		}
		return w.walk(ctx, nil, b, rel)
	}
	if !aIsDir && !bIsDir {
		return w.add(rel, a, b)
	}
	var (
		wg         sync.WaitGroup
		ac, bc     map[string]fs.Entry
		aerr, berr error
	)
	wg.Go(func() { ac, aerr = children(ctx, ad) })
	wg.Go(func() { bc, berr = children(ctx, bd) })
	wg.Wait()
	if err := errors.Join(aerr, berr); err != nil {
		return err
	}
	type item struct{ name, key string }
	var items []item
	for name, e := range bc {
		items = append(items, item{name, sortKey(rel, name, e.IsDir())})
	}
	for name, e := range ac {
		if bc[name] == nil {
			items = append(items, item{name, sortKey(rel, name, e.IsDir())})
		}
	}
	slices.SortFunc(items, func(x, y item) int { return strings.Compare(x.key, y.key) })
	for _, it := range items {
		if err := w.walk(ctx, ac[it.name], bc[it.name], path.Join(rel, it.name)); err != nil {
			return err
		}
	}
	return nil
}

func sortKey(rel, name string, dir bool) string {
	switch {
	case rel == "" && name == ".git":
		return "\xff" // not valid in UTF-8, so after every ordinary name
	case dir:
		return name + "/"
	}
	return name
}
