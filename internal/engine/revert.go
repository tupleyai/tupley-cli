package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/ignorefs"
	"github.com/kopia/kopia/fs/localfs"
	"github.com/kopia/kopia/snapshot/restore"
)

// ErrNotInSnapshot means that a snapshot has nothing at the given path.
var ErrNotInSnapshot = errors.New("not in the snapshot")

// DirItem is an entry of a directory in a snapshot.
type DirItem struct {
	Name string
	Dir  bool
	Size int64
}

func (k *Kopia) lookup(ctx context.Context, id, rel string) (fs.Entry, error) {
	e, _, err := k.root(ctx, id)
	if err != nil {
		return nil, err
	}
	for _, name := range strings.Split(rel, "/") {
		if name == "" {
			continue
		}
		d, ok := e.(fs.Directory)
		if !ok {
			return nil, ErrNotInSnapshot
		}
		if e, err = d.Child(ctx, name); errors.Is(err, fs.ErrEntryNotFound) {
			return nil, ErrNotInSnapshot
		} else if err != nil {
			return nil, err
		}
	}
	return e, nil
}

// SnapshotDir implements Engine.
func (k *Kopia) SnapshotDir(ctx context.Context, id, dir string) ([]DirItem, error) {
	e, err := k.lookup(ctx, id, dir)
	if err != nil {
		return nil, err
	}
	d, ok := e.(fs.Directory)
	if !ok {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	var out []DirItem
	err = fs.IterateEntries(ctx, d, func(_ context.Context, c fs.Entry) error {
		out = append(out, DirItem{c.Name(), c.IsDir(), c.Size()})
		return nil
	})
	return out, err
}

// SnapshotFile implements Engine.
func (k *Kopia) SnapshotFile(ctx context.Context, id, file string) ([]byte, error) {
	e, err := k.lookup(ctx, id, file)
	if err != nil {
		return nil, err
	}
	f, ok := e.(fs.File)
	if !ok {
		return nil, fmt.Errorf("%s is not a file", file)
	}
	return readAll(ctx, f)
}

func readAll(ctx context.Context, f fs.File) ([]byte, error) {
	r, err := f.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// RevertOptions controls Revert.
type RevertOptions struct {
	Sub         string   // go back to this directory of the snapshot instead of its root
	IgnoreRules []string // same meaning as in Source
	// Captured is a snapshot of the target as it is now, and CapturedSub the place
	// in it. Revert then changes a file only if the snapshot has it exactly as it
	// is on disk, so nothing can be lost. Required unless DryRun is set.
	Captured    string
	CapturedSub string
	DryRun      bool
	// Secrets says that the snapshot was saved with the secret files, so one that
	// it does not have was not there. CurrentSecrets says the same of a save made
	// now; only a dry run needs it, because it has no Captured.
	Secrets        bool
	CurrentSecrets bool
}

// RevertResult says what Revert did, or would do.
type RevertResult struct {
	// Changes to the disk: Added files came back, Deleted ones were removed.
	Changes []Change
	// Kept are files that the snapshot has differently, but that were left alone
	// because a save does not capture them (ignored files, and secrets unless
	// saves include them).
	Kept []string
	// NotWritten is what the snapshot has but this system cannot hold.
	NotWritten []NotWritten
}

// diskFile is a file that Revert may replace or remove.
type diskFile struct {
	mode os.FileMode
	size int64
	time time.Time
}

type diskTree struct {
	files map[string]diskFile
	dirs  map[string]bool
}

func treeOf(ctx context.Context, d fs.Directory) (diskTree, error) {
	t := diskTree{map[string]diskFile{}, map[string]bool{}}
	var walk func(d fs.Directory, rel string) error
	walk = func(d fs.Directory, rel string) error {
		return fs.IterateEntries(ctx, d, func(_ context.Context, e fs.Entry) error {
			p := path.Join(rel, e.Name())
			if sub, ok := e.(fs.Directory); ok {
				t.dirs[p] = true
				return walk(sub, p)
			}
			t.files[p] = diskFile{e.Mode(), e.Size(), e.ModTime()}
			return nil
		})
	}
	return t, walk(d, "")
}

func (f diskFile) is(st os.FileInfo) bool {
	return SameMode(st.Mode(), f.mode) && (st.Mode()&os.ModeSymlink != 0 || st.Size() == f.size) && st.ModTime().Equal(f.time)
}

// withIgnoreFiles is a directory on disk with the ignore files of a snapshot.
type withIgnoreFiles struct {
	fs.Directory
	from fs.Directory // may be nil
}

func (d withIgnoreFiles) Child(ctx context.Context, name string) (fs.Entry, error) {
	if name == IgnoreFile {
		if d.from == nil {
			return nil, fs.ErrEntryNotFound
		}
		return d.from.Child(ctx, name)
	}
	return d.Directory.Child(ctx, name)
}

func (d withIgnoreFiles) Iterate(ctx context.Context) (fs.DirectoryIterator, error) {
	it, err := d.Directory.Iterate(ctx)
	return withIgnoreIter{it, d.from}, err
}

type withIgnoreIter struct {
	fs.DirectoryIterator
	from fs.Directory
}

func (i withIgnoreIter) Next(ctx context.Context) (fs.Entry, error) {
	e, err := i.DirectoryIterator.Next(ctx)
	if d, ok := e.(fs.Directory); ok && err == nil {
		w := withIgnoreFiles{Directory: d}
		if i.from != nil {
			if c, err := i.from.Child(ctx, d.Name()); err == nil {
				w.from, _ = c.(fs.Directory)
			}
		}
		return w, nil
	}
	return e, err
}

// Revert makes a directory match a snapshot, in place. Unlike Restore it touches
// only what a save captures, writes only what differs, and gives the files it
// writes the current time, so that build tools notice.
func (k *Kopia) Revert(ctx context.Context, id, target string, opts RevertOptions) (RevertResult, error) {
	var res RevertResult
	if opts.Captured == "" && !opts.DryRun {
		return res, errors.New("revert needs a snapshot of the current state")
	}
	entry, err := k.lookup(ctx, id, opts.Sub)
	if err != nil {
		return res, err
	}
	root, ok := entry.(fs.Directory)
	if !ok {
		return res, fmt.Errorf("%s is not a directory", opts.Sub)
	}
	var skip skipped
	root = holdable(root, &skip)
	if real, err := filepath.EvalSymlinks(target); err == nil {
		target = real
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		return res, err
	}
	local, err := localfs.Directory(target)
	if err != nil {
		return res, err
	}
	visible := func(d fs.Directory, secrets bool) (diskTree, error) {
		f := &filterDir{Directory: d}
		if !secrets {
			f.secrets = func(string) {}
		}
		return treeOf(ctx, ignorefs.New(f, policyTree(opts.IgnoreRules)))
	}

	// What may be changed: everything that the snapshot of the current state has,
	// or, for a dry run, would have.
	var now diskTree
	if opts.Captured != "" {
		e, err := k.lookup(ctx, opts.Captured, opts.CapturedSub)
		if err != nil {
			return res, err
		}
		d, ok := e.(fs.Directory)
		if !ok {
			return res, fmt.Errorf("%s is not a directory", opts.CapturedSub)
		}
		if now, err = treeOf(ctx, d); err != nil {
			return res, err
		}
	} else if now, err = visible(local, opts.CurrentSecrets); err != nil {
		return res, err
	}
	// Files that the rules of the snapshot ignore are not missing from it.
	then, err := visible(withIgnoreFiles{local, root}, opts.Secrets)
	if err != nil {
		return res, err
	}

	r := &revert{ctx: ctx, target: target, now: now, folded: map[string]string{}, res: &res, skip: &skip,
		remove: map[string]bool{}, gone: map[string]bool{}, files: map[string]bool{}, dirs: map[string]fs.Directory{}}
	for p := range now.files {
		r.folded[strings.ToLower(p)] = p
	}
	if err := r.plan(root, "", true, true); err != nil {
		return res, err
	}
	for p, f := range now.files {
		if r.files[p] || r.under(p) || skip.has(p) {
			continue
		}
		if _, ok := then.files[p]; !ok {
			continue
		}
		st, err := os.Lstat(r.full(p))
		if errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return res, err
		}
		if !f.is(st) {
			res.Kept = append(res.Kept, p)
			continue
		}
		r.remove[p] = true
		res.Changes = append(res.Changes, Change{Path: p, Kind: Deleted, Size: f.size})
	}
	sort.Slice(res.Changes, func(i, j int) bool { return res.Changes[i].Path < res.Changes[j].Path })
	sort.Strings(res.Kept)
	res.NotWritten = skip.list()
	if opts.DryRun {
		return res, nil
	}
	err = r.apply(then.dirs)
	res.NotWritten = skip.list()
	res.Changes = slices.DeleteFunc(res.Changes, func(c Change) bool { return c.Kind == Added && skip.has(c.Path) })
	return res, err
}

type revert struct {
	ctx    context.Context
	target string
	now    diskTree
	folded map[string]string // lower case -> name in now.files
	res    *RevertResult
	skip   *skipped

	files  map[string]bool         // of the snapshot
	dirs   map[string]fs.Directory // of the snapshot, unless they are to be left alone
	order  []string                // of dirs, parents first
	write  []pending
	remove map[string]bool // files in the way or not in the snapshot
	gone   map[string]bool // directories in the way of a file
}

type pending struct {
	rel   string
	entry fs.Entry
}

func (r *revert) full(rel string) string { return filepath.Join(r.target, filepath.FromSlash(rel)) }

// under reports whether p is in a directory that will be replaced by a file.
func (r *revert) under(p string) bool {
	for d := path.Dir(p); d != "."; d = path.Dir(d) {
		if r.gone[d] {
			return true
		}
	}
	return false
}

// captured reports whether the thing at rel can be brought back later.
func (r *revert) captured(rel string, st os.FileInfo) (name string, ok bool) {
	if f, ok := r.now.files[rel]; ok {
		return rel, f.is(st)
	}
	// On a file system that ignores case it may be there under another name.
	other, ok := r.folded[strings.ToLower(rel)]
	if !ok || !r.now.files[other].is(st) {
		return "", false
	}
	so, err := os.Lstat(r.full(other))
	return other, err == nil && os.SameFile(st, so)
}

// plan compares a directory of the snapshot with the disk. Exists says that the
// directory is on disk now, visible that a save captures it.
func (r *revert) plan(d fs.Directory, rel string, exists, visible bool) error {
	r.dirs[rel] = d
	r.order = append(r.order, rel)
	return fs.IterateEntries(r.ctx, d, func(_ context.Context, e fs.Entry) error {
		p := path.Join(rel, e.Name())
		sub, isDir := e.(fs.Directory)
		if !isDir {
			r.files[p] = true
		}
		var st os.FileInfo
		if exists {
			var err error
			if st, err = os.Lstat(r.full(p)); errors.Is(err, os.ErrNotExist) {
				st = nil
			} else if err != nil {
				return err
			}
		}
		if exists && !visible { // an ignored directory: hands off
			if st == nil && !isDir {
				r.res.Kept = append(r.res.Kept, p)
			}
			if isDir || st == nil {
				return nil
			}
		}
		if isDir {
			switch {
			case st == nil:
				return r.plan(sub, p, false, true)
			case st.IsDir():
				return r.plan(sub, p, true, r.now.dirs[p] || r.hasFolded(p))
			}
			name, ok := r.captured(p, st)
			if !ok {
				return fmt.Errorf("%s is in the way of a directory and is not saved, because it is ignored or changing; move it away and try again", r.full(p))
			}
			r.remove[name] = true
			r.res.Changes = append(r.res.Changes, Change{Path: name, Kind: Deleted, Size: st.Size()})
			return r.plan(sub, p, false, true)
		}
		if st == nil {
			r.write = append(r.write, pending{p, e})
			r.res.Changes = append(r.res.Changes, Change{Path: p, Kind: Added, Size: e.Size()})
			return nil
		}
		if st.IsDir() {
			if err := r.replaceable(p); err != nil {
				return err
			}
			r.gone[p] = true
			for f, d := range r.now.files {
				if strings.HasPrefix(f, p+"/") {
					r.res.Changes = append(r.res.Changes, Change{Path: f, Kind: Deleted, Size: d.size})
				}
			}
			r.write = append(r.write, pending{p, e})
			r.res.Changes = append(r.res.Changes, Change{Path: p, Kind: Added, Size: e.Size()})
			return nil
		}
		same, err := r.same(p, st, e)
		if err != nil {
			return err
		}
		name, ok := r.captured(p, st)
		if same && (name == p || !ok) {
			return nil
		}
		if !ok {
			r.res.Kept = append(r.res.Kept, p)
			return nil
		}
		if name != p { // renamed to another case since
			r.remove[name] = true
			r.files[name] = true
		} else if st.Mode().Type() != e.Mode().Type() {
			r.remove[p] = true
		}
		r.write = append(r.write, pending{p, e})
		r.res.Changes = append(r.res.Changes, Change{Path: p, Kind: Modified, Size: e.Size()})
		return nil
	})
}

func (r *revert) hasFolded(dir string) bool {
	for d := range r.now.dirs {
		if strings.EqualFold(d, dir) {
			return true
		}
	}
	return false
}

// replaceable makes sure that a directory in the way of a file holds nothing that
// a save does not capture.
func (r *revert) replaceable(dir string) error {
	return filepath.WalkDir(r.full(dir), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(r.target, p)
		if err != nil {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if f, ok := r.now.files[filepath.ToSlash(rel)]; !ok || !f.is(st) {
			return fmt.Errorf("the directory %s is in the way of a file and has files that are not saved, such as %s; move it away and try again", r.full(dir), p)
		}
		return nil
	})
}

// same reports whether the disk already has what the snapshot has.
func (r *revert) same(rel string, st os.FileInfo, e fs.Entry) (bool, error) {
	if st.Mode().Type() != e.Mode().Type() {
		return false, nil
	}
	switch e := e.(type) {
	case fs.Symlink:
		a, err := os.Readlink(r.full(rel))
		if err != nil {
			return false, err
		}
		b, err := e.Readlink(r.ctx)
		return filepath.ToSlash(a) == filepath.ToSlash(b), err
	case fs.File:
		if !SameMode(st.Mode(), e.Mode()) || st.Size() != e.Size() {
			return false, nil
		}
		if st.ModTime().Equal(e.ModTime()) {
			return true, nil
		}
		return r.sameContent(rel, e)
	}
	return false, nil
}

func (r *revert) sameContent(rel string, e fs.File) (bool, error) {
	a, err := os.Open(r.full(rel))
	if errors.Is(err, os.ErrPermission) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	defer a.Close()
	b, err := e.Open(r.ctx)
	if err != nil {
		return false, err
	}
	defer b.Close()
	x, y := make([]byte, 256<<10), make([]byte, 256<<10)
	for {
		n, errA := io.ReadFull(a, x)
		m, errB := io.ReadFull(b, y)
		if n != m || !bytes.Equal(x[:n], y[:m]) {
			return false, nil
		}
		for _, err := range []error{errA, errB} {
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				return false, err
			}
		}
		if errA != nil || errB != nil {
			return true, nil
		}
	}
}

// apply deletes first. On a file system that ignores case a file can be both
// removed and written, under different names.
func (r *revert) apply(knownDirs map[string]bool) error {
	for p := range r.remove {
		if err := os.Remove(r.full(p)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for p := range r.gone {
		if err := os.RemoveAll(r.full(p)); err != nil {
			return err
		}
	}
	var old []string
	for d := range r.now.dirs {
		if _, ok := r.dirs[d]; !ok && knownDirs[d] {
			old = append(old, d)
		}
	}
	sort.Slice(old, func(i, j int) bool { return len(old[i]) > len(old[j]) })
	for _, d := range old {
		_ = os.Remove(r.full(d)) // fails, as intended, when it still holds ignored files
	}

	var chmod []string
	for _, d := range r.order {
		st, err := os.Lstat(r.full(d))
		switch {
		case errors.Is(err, os.ErrNotExist):
			err = os.Mkdir(r.full(d), 0o700)
			chmod = append(chmod, d)
		case err == nil && d != "" && r.now.dirs[d] && !SameMode(st.Mode(), r.dirs[d].Mode()):
			chmod = append(chmod, d)
		}
		if err != nil {
			return err
		}
	}
	out := &restore.FilesystemOutput{
		TargetPath: r.target, OverwriteFiles: true, OverwriteSymlinks: true,
		WriteFilesAtomically: true, SkipOwners: true, SkipTimes: true,
	}
	if err := out.Init(r.ctx); err != nil {
		return err
	}
	var wg sync.WaitGroup
	errs := make([]error, len(r.write))
	slots := make(chan struct{}, 16)
	for i, w := range r.write {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			if errs[i] = r.ctx.Err(); errs[i] != nil {
				return
			}
			switch e := w.entry.(type) {
			case fs.Symlink:
				errs[i] = r.skip.refused(w.rel, out.CreateSymlink(r.ctx, w.rel, e))
			case fs.File:
				if errs[i] = makeReplaceable(r.full(w.rel)); errs[i] != nil {
					return
				}
				errs[i] = r.skip.refused(w.rel, out.WriteFile(r.ctx, w.rel, e, func(int64) {}))
			default:
				errs[i] = fmt.Errorf("%s is neither a file nor a link", w.rel)
			}
		}()
	}
	wg.Wait()
	for i := len(chmod) - 1; i >= 0; i-- {
		errs = append(errs, os.Chmod(r.full(chmod[i]), r.dirs[chmod[i]].Mode().Perm()))
	}
	return errors.Join(errs...)
}
