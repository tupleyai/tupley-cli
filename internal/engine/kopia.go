package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/localfs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/restore"
	"github.com/kopia/kopia/snapshot/snapshotfs"
	"github.com/kopia/kopia/snapshot/upload"
)

// Config configures a Kopia engine.
type Config struct {
	// CacheDir holds local copies of encrypted blobs of S3 repositories. It may
	// be deleted at any time.
	CacheDir string
	// Trusted says that nobody has written to the repository since this machine
	// last did, so what CacheDir knows about it is complete.
	Trusted bool
	// New says that the repository does not exist yet.
	New bool
	// ReadOnly makes Open fail instead of creating a missing repository.
	ReadOnly bool
}

// Kopia implements Engine with the Kopia library.
type Kopia struct {
	cfg        Config
	configFile string
	st         *storage
	rep        repo.Repository
	fatal      atomic.Pointer[error]
}

// NewKopia returns an engine that is not open yet.
func NewKopia(cfg Config) *Kopia { return &Kopia{cfg: cfg} }

var handleCounter atomic.Int64

// Open implements Engine.
func (k *Kopia) Open(ctx context.Context, loc Location, password string) (err error) {
	if password == "" {
		return errors.New("repository passphrase is empty")
	}
	if err := os.MkdirAll(k.cfg.CacheDir, 0o700); err != nil {
		return err
	}
	st, err := openStorage(ctx, loc, k.cfg)
	if err != nil {
		return err
	}
	// The format blob exists exactly when the repository does.
	exists, err := st.exists(ctx, "kopia.repository")
	if err != nil {
		return err
	}
	if !exists {
		if k.cfg.ReadOnly {
			return ErrNoRepository
		}
		if err := repo.Initialize(ctx, st, nil, password); err != nil && !errors.Is(err, repo.ErrAlreadyInitialized) {
			return fmt.Errorf("create repository: %w", err)
		}
	}
	st.id = fmt.Sprintf("%d-%d", os.Getpid(), handleCounter.Add(1))
	openStorages.Store(st.id, st)
	k.st = st
	k.configFile = filepath.Join(k.cfg.CacheDir, "repo-"+st.id+".config")
	defer func() {
		if err != nil {
			k.cleanup()
		}
	}()

	ci := st.ConnectionInfo()
	lc := repo.LocalConfig{
		// A fixed identity keeps host and user names out of the repository.
		ClientOptions: repo.ClientOptions{Hostname: "tupley", Username: "tupley", ReadOnly: k.cfg.ReadOnly},
		Storage:       &ci,
		// s3Blobs keeps the local copies.
		Caching: &content.CachingOptions{},
	}
	b, err := json.Marshal(lc)
	if err != nil {
		return err
	}
	if err := os.WriteFile(k.configFile, b, 0o600); err != nil {
		return err
	}
	k.rep, err = repo.Open(ctx, k.configFile, password, &repo.Options{
		DisableRepositoryLog: true,
		DoNotWaitForUpgrade:  true,
		// Kopia's default handler exits the process.
		OnFatalError: func(err error) { k.fatal.Store(&err) },
	})
	if errors.Is(err, repo.ErrInvalidPassword) {
		return ErrBadPassword
	}
	if err != nil {
		return fmt.Errorf("open repository: %w", err)
	}
	return nil
}

func (k *Kopia) cleanup() {
	openStorages.Delete(k.st.id)
	os.Remove(k.configFile)
	os.Remove(k.configFile + ".mlock")
}

// Flush implements Engine.
func (k *Kopia) Flush(ctx context.Context) error {
	if err := k.st.flush(ctx); err != nil {
		return err
	}
	return k.fatalErr()
}

// Close implements Engine.
func (k *Kopia) Close(ctx context.Context) error {
	if k.rep == nil {
		return nil
	}
	defer k.cleanup()
	return k.rep.Close(ctx)
}

func (k *Kopia) fatalErr() error {
	if e := k.fatal.Load(); e != nil {
		return *e
	}
	return nil
}

// Save implements Engine.
func (k *Kopia) Save(ctx context.Context, sources []Source, opts SaveOptions) (SaveResult, error) {
	var (
		mu      sync.Mutex
		secrets = map[string]bool{}
	)
	var secret func(string)
	if !opts.IncludeSecrets {
		secret = func(rel string) {
			mu.Lock()
			secrets[rel] = true
			mu.Unlock()
		}
	}
	res, err := k.write(ctx, func(w repo.RepositoryWriter, out map[string]string) error {
		for _, src := range sources {
			hide := secret
			if src.IncludeSecrets {
				hide = nil
			}
			var prev []*snapshot.Manifest
			var last fs.Entry
			if id := opts.Previous[src.Name]; id != "" {
				// Only a speed-up: without it every file is read again.
				if m, err := snapshot.LoadSnapshot(ctx, w, manifest.ID(id)); err == nil {
					prev = append(prev, m)
					if runtime.GOOS == "windows" {
						if last, err = snapshotfs.SnapshotRoot(w, m); err != nil {
							last = nil
						}
					}
				}
			}
			entry, err := sourceEntry(ctx, src, hide, last)
			if err != nil {
				return fmt.Errorf("%w: source %s: %w", ErrSource, src.Name, err)
			}
			id, err := k.upload(ctx, w, src.Name, entry, policyTree(src.IgnoreRules), prev, false)
			if err != nil {
				return err
			}
			out[src.Name] = id
		}
		return nil
	})
	for s := range secrets {
		res.SkippedSecrets = append(res.SkippedSecrets, s)
	}
	sort.Strings(res.SkippedSecrets)
	return res, err
}

// CopyFrom implements Engine.
func (k *Kopia) CopyFrom(ctx context.Context, src Engine, snapshots map[string]string) (SaveResult, error) {
	from, ok := src.(*Kopia)
	if !ok {
		return SaveResult{}, fmt.Errorf("cannot copy from a %T", src)
	}
	return k.write(ctx, func(w repo.RepositoryWriter, out map[string]string) error {
		for name, id := range snapshots {
			root, _, err := from.root(ctx, id)
			if err != nil {
				return err
			}
			if out[name], err = k.upload(ctx, w, name, root, policyTree(nil), nil, true); err != nil {
				return err
			}
		}
		return nil
	})
}

// write runs one Kopia write session. Nothing becomes visible if fn fails.
func (k *Kopia) write(ctx context.Context, fn func(w repo.RepositoryWriter, out map[string]string) error) (SaveResult, error) {
	before := k.st.uploaded.Load()
	out := map[string]string{}
	err := repo.WriteSession(ctx, k.rep, repo.WriteSessionOptions{Purpose: "tupley save"},
		func(_ context.Context, w repo.RepositoryWriter) error { return fn(w, out) })
	if err == nil {
		err = k.fatalErr()
	}
	return SaveResult{Snapshots: out, BytesUploaded: k.st.uploaded.Load() - before}, err
}

// uploadErrors collects the files Kopia could not read.
type uploadErrors struct {
	upload.NullUploadProgress
	mu   sync.Mutex
	errs []string
}

func (u *uploadErrors) Error(p string, err error, _ bool) {
	if errors.Is(err, os.ErrNotExist) {
		return // deleted while we were scanning: the same as deleted before
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.errs = append(u.errs, fmt.Sprintf("%s: %v", p, err))
}

func (k *Kopia) upload(ctx context.Context, w repo.RepositoryWriter, name string, entry fs.Entry, tree *policy.Tree, prev []*snapshot.Manifest, verbatim bool) (string, error) {
	u := upload.NewUploader(w)
	u.DisableIgnoreRules = verbatim
	progress := &uploadErrors{}
	u.Progress = progress
	stop := context.AfterFunc(ctx, u.Cancel)
	defer stop()

	man, err := u.Upload(ctx, entry, tree, snapshot.SourceInfo{Host: "tupley", UserName: "tupley", Path: name}, prev...)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return "", fmt.Errorf("snapshot %s: %w", name, err)
	}
	if len(progress.errs) > 0 {
		sort.Strings(progress.errs)
		shown := progress.errs[:min(len(progress.errs), 5)]
		return "", fmt.Errorf("%w: %d file(s) in %s could not be read, so the checkpoint would be incomplete; fix the permissions or list them in %s:\n  %s",
			ErrSource, len(progress.errs), name, IgnoreFile, strings.Join(shown, "\n  "))
	}
	if man.IncompleteReason != "" {
		return "", fmt.Errorf("snapshot %s is incomplete: %s", name, man.IncompleteReason)
	}
	id, err := snapshot.SaveSnapshot(ctx, w, man)
	return string(id), err
}

func (k *Kopia) root(ctx context.Context, id string) (fs.Entry, *snapshot.Manifest, error) {
	man, err := snapshot.LoadSnapshot(ctx, k.rep, manifest.ID(id))
	if err != nil {
		return nil, nil, fmt.Errorf("load snapshot %s: %w", id, err)
	}
	e, err := snapshotfs.SnapshotRoot(k.rep, man)
	return e, man, err
}

// Restore implements Engine.
func (k *Kopia) Restore(ctx context.Context, snapshotID string, targets map[string]string, opts RestoreOptions) error {
	root, man, err := k.root(ctx, snapshotID)
	if err != nil {
		return err
	}
	name := man.Source.Path
	if target, ok := targets[name]; ok {
		return k.restoreEntry(ctx, root, name, target, opts)
	}
	dir, ok := root.(fs.Directory)
	if !ok {
		return fmt.Errorf("no target path given for %q", name)
	}
	parts, err := children(ctx, dir)
	if err != nil {
		return err
	}
	for part := range parts { // check all before writing anything
		if targets[name+"/"+part] == "" {
			return fmt.Errorf("no target path given for %q", name+"/"+part)
		}
	}
	for part, e := range parts {
		if err := k.restoreEntry(ctx, e, part, targets[name+"/"+part], opts); err != nil {
			return err
		}
	}
	return nil
}

func (k *Kopia) restoreEntry(ctx context.Context, root fs.Entry, name, target string, opts RestoreOptions) (err error) {
	if !filepath.IsAbs(target) {
		return fmt.Errorf("target path %q for %q is not absolute", target, name)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	// Follow a symlinked target itself, but never symlinks below it.
	if real, err := filepath.EvalSymlinks(target); err == nil {
		target = real
	}

	var before map[string]bool
	if opts.Prune {
		if before, err = localFiles(ctx, target, opts.IgnoreRules); err != nil {
			return err
		}
	}
	var skip skipped
	if d, ok := root.(fs.Directory); ok {
		root = holdable(d, &skip)
	}
	files := map[string]bool{}
	if err := clearConflicts(ctx, root, target, "", opts.Prune, files); err != nil {
		return err
	}

	out := &output{FilesystemOutput: &restore.FilesystemOutput{
		TargetPath:           target,
		OverwriteDirectories: true,
		OverwriteFiles:       true,
		OverwriteSymlinks:    true,
		// Only matters for directories that already existed and belong to someone
		// else, such as a mounted workspace root.
		IgnorePermissionErrors: true,
		// Replaces read-only files (git objects) and never leaves half a file.
		WriteFilesAtomically: true,
		// User IDs mean nothing on another machine.
		SkipOwners: true,
	}, root: root, skip: &skip}
	out.create = *out.FilesystemOutput
	out.create.WriteFilesAtomically = false
	if err := errors.Join(out.Init(ctx), out.create.Init(ctx)); err != nil {
		return err
	}
	cancel := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { close(cancel) })
	defer stop()
	_, err = restore.Entry(ctx, k.rep, out, root, restore.Options{
		RestoreDirEntryAtDepth: math.MaxInt32, // restore everything, no placeholders
		Cancel:                 cancel,
		Parallel:               16, // mostly waiting for the network
	})
	if err == nil {
		err = errors.Join(ctx.Err(), k.fatalErr())
	}
	if err != nil {
		return fmt.Errorf("restore %s: %w", name, err)
	}
	if opts.NotWritten != nil {
		for _, n := range skip.list() {
			opts.NotWritten(name, n)
		}
	}

	if opts.Prune {
		// The snapshot may have brought its own .tupleyignore. Delete only what
		// both the old and the new rules would have captured.
		after, err := localFiles(ctx, target, opts.IgnoreRules)
		if err != nil {
			return err
		}
		return prune(ctx, root, target, before, after, files)
	}
	return nil
}

// output replaces existing files atomically, but writes new files directly:
// an atomic write flushes the file to disk, which takes most of the time when a
// whole workspace is restored.
type output struct {
	*restore.FilesystemOutput
	create restore.FilesystemOutput
	root   fs.Entry // what is restored
	skip   *skipped
}

// WriteFile implements restore.Output.
func (o *output) WriteFile(ctx context.Context, rel string, f fs.File, cb restore.FileWriteProgress) error {
	return o.skip.refused(rel, o.writeFile(ctx, rel, f, cb))
}

func (o *output) writeFile(ctx context.Context, rel string, f fs.File, cb restore.FileWriteProgress) error {
	st, err := os.Lstat(filepath.Join(o.TargetPath, filepath.FromSlash(rel)))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return o.create.WriteFile(ctx, rel, f, cb)
	case err != nil:
		return err
	case SameMode(st.Mode(), f.Mode()) && st.Size() == f.Size() && st.ModTime().Equal(f.ModTime()):
		return nil // unchanged, by the rule Save uses as well
	}
	if err := makeReplaceable(filepath.Join(o.TargetPath, filepath.FromSlash(rel))); err != nil {
		return err
	}
	return o.FilesystemOutput.WriteFile(ctx, rel, f, cb)
}

// CreateSymlink implements restore.Output. Windows has one kind of link for files and
// one for directories, and Go chooses by what is there, so a directory comes first.
func (o *output) CreateSymlink(ctx context.Context, rel string, e fs.Symlink) error {
	if runtime.GOOS != "windows" {
		return o.FilesystemOutput.CreateSymlink(ctx, rel, e)
	}
	to, err := e.Readlink(ctx)
	if err != nil {
		return err
	}
	if dir := path.Join(path.Dir(rel), filepath.ToSlash(to)); snapshotHasDir(ctx, o.root, dir) {
		if err := os.MkdirAll(filepath.Join(o.TargetPath, filepath.FromSlash(dir)), 0o700); err != nil {
			return err
		}
	}
	// Kopia cannot set the time of a link to a directory.
	link := *o.FilesystemOutput
	link.SkipTimes = true
	if err := link.CreateSymlink(ctx, rel, e); err != nil {
		return o.skip.refused(rel, err)
	}
	return setLinkTime(filepath.Join(o.TargetPath, filepath.FromSlash(rel)), e.ModTime())
}

// makeReplaceable prepares a file for a rename over it, which Windows refuses if the
// file is read-only, as git objects are.
func makeReplaceable(name string) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	st, err := os.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Mode()&0o200 != 0 {
		return nil // whatever is wrong, the rename says so
	}
	return os.Chmod(name, 0o600)
}

func localFiles(ctx context.Context, dir string, ignoreRules []string) (map[string]bool, error) {
	if fi, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) || (err == nil && !fi.IsDir()) {
		return nil, nil
	}
	d, err := localfs.Directory(dir)
	if err != nil {
		return nil, err
	}
	return visibleFiles(ctx, d, ignoreRules)
}

// clearConflicts removes whatever is in the way of a snapshot entry because its
// type differs (file, directory, symlink), and records the snapshot's files.
func clearConflicts(ctx context.Context, e fs.Entry, target, rel string, removeDirs bool, files map[string]bool) error {
	full := filepath.Join(target, filepath.FromSlash(rel))
	st, err := os.Lstat(full)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case st.Mode().Type() != e.Mode().Type():
		if st.IsDir() && !removeDirs {
			return fmt.Errorf("%s is a directory, but the checkpoint has a file there; move it away and retry", full)
		}
		if err := os.RemoveAll(full); err != nil {
			return err
		}
	}
	dir, ok := e.(fs.Directory)
	if !ok {
		files[rel] = true
		return nil
	}
	return fs.IterateEntries(ctx, dir, func(ctx context.Context, c fs.Entry) error {
		return clearConflicts(ctx, c, target, path.Join(rel, c.Name()), removeDirs, files)
	})
}

// prune deletes files that are not in the snapshot, then directories that this
// left empty and that the snapshot does not have.
func prune(ctx context.Context, root fs.Entry, target string, before, after, files map[string]bool) error {
	dirs := map[string]bool{}
	for p := range before {
		if files[p] || !after[p] {
			continue
		}
		if err := os.Remove(filepath.Join(target, filepath.FromSlash(p))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	ordered := make([]string, 0, len(dirs))
	for d := range dirs {
		ordered = append(ordered, d)
	}
	sort.Slice(ordered, func(i, j int) bool { return len(ordered[i]) > len(ordered[j]) })
	for _, d := range ordered {
		if !snapshotHasDir(ctx, root, d) {
			_ = os.Remove(filepath.Join(target, filepath.FromSlash(d))) // fails, as intended, when not empty
		}
	}
	return nil
}

func snapshotHasDir(ctx context.Context, e fs.Entry, rel string) bool {
	for _, name := range strings.Split(rel, "/") {
		d, ok := e.(fs.Directory)
		if !ok {
			return false
		}
		c, err := d.Child(ctx, name)
		if err != nil {
			return false
		}
		e = c
	}
	return e.IsDir()
}

// Diff implements Engine.
func (k *Kopia) Diff(ctx context.Context, fromID, toID string) ([]Change, error) {
	var from fs.Entry
	if fromID != "" {
		var err error
		if from, _, err = k.root(ctx, fromID); err != nil {
			return nil, err
		}
	}
	to, _, err := k.root(ctx, toID)
	if err != nil {
		return nil, err
	}
	var out []Change
	if err := diff(ctx, from, to, "", &out); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// diff compares two snapshot entries, either of which may be nil. Identical
// subtrees share an object ID and are skipped without reading them.
func diff(ctx context.Context, a, b fs.Entry, rel string, out *[]Change) error {
	ad, aIsDir := a.(fs.Directory)
	bd, bIsDir := b.(fs.Directory)
	if a != nil && b != nil && a.Mode() == b.Mode() && objectID(a) == objectID(b) {
		return nil
	}
	if a != nil && b != nil && aIsDir != bIsDir {
		if err := diff(ctx, a, nil, rel, out); err != nil {
			return err
		}
		return diff(ctx, nil, b, rel, out)
	}
	if !aIsDir && !bIsDir {
		if rel == "" { // the source is a single file
			if b != nil {
				rel = b.Name()
			} else {
				rel = a.Name()
			}
		}
		switch {
		case a == nil:
			*out = append(*out, Change{rel, Added, b.Size(), objectID(b)})
		case b == nil:
			*out = append(*out, Change{rel, Deleted, a.Size(), objectID(a)})
		default:
			*out = append(*out, Change{rel, Modified, b.Size(), objectID(b)})
		}
		return nil
	}
	ac, err := children(ctx, ad)
	if err != nil {
		return err
	}
	bc, err := children(ctx, bd)
	if err != nil {
		return err
	}
	for name, e := range ac {
		if err := diff(ctx, e, bc[name], path.Join(rel, name), out); err != nil {
			return err
		}
	}
	for name, e := range bc {
		if ac[name] == nil {
			if err := diff(ctx, nil, e, path.Join(rel, name), out); err != nil {
				return err
			}
		}
	}
	return nil
}

func children(ctx context.Context, d fs.Directory) (map[string]fs.Entry, error) {
	out := map[string]fs.Entry{}
	if d == nil {
		return out, nil
	}
	err := fs.IterateEntries(ctx, d, func(_ context.Context, e fs.Entry) error {
		out[e.Name()] = e
		return nil
	})
	return out, err
}

func objectID(e fs.Entry) string {
	return e.(snapshot.HasDirEntry).DirEntry().ObjectID.String()
}
