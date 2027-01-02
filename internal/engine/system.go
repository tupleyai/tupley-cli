package engine

import (
	"context"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/kopia/kopia/fs"
)

// Steps move between systems, and Windows can hold less than the others: no
// permissions but read-only, fewer file names, and no links without a privilege.

// SameMode reports whether two modes are the same as far as this system can tell.
func SameMode(a, b os.FileMode) bool {
	if runtime.GOOS == "windows" {
		return sameOnWindows(a, b)
	}
	return a == b
}

func sameOnWindows(a, b os.FileMode) bool {
	return a.Type() == b.Type() && (!a.IsRegular() || a&0o200 == b&0o200)
}

// modeFromWindows is the mode that a step gets for a file on Windows: what the last step
// had, unless that is no longer true, so that a script saved on Linux stays executable.
// Otherwise it is the usual one, not the 0666 or 0777 that Go reports there.
func modeFromWindows(now os.FileMode, last fs.Entry) os.FileMode {
	switch {
	case last != nil && sameOnWindows(now, last.Mode()):
		return last.Mode()
	case now.IsDir():
		return os.ModeDir | 0o755
	case now&os.ModeSymlink != 0:
		return os.ModeSymlink | 0o777
	case now&0o200 == 0:
		return now.Type() | 0o444
	}
	return now.Type() | 0o644
}

// Entries of a disk on Windows, with the mode they get in a step.
type (
	modeFile struct {
		fs.File
		mode os.FileMode
	}
	// modeLink also has slashes in its target, for the same reason.
	modeLink struct {
		fs.Symlink
		mode os.FileMode
	}
)

func (f modeFile) Mode() os.FileMode { return f.mode }
func (l modeLink) Mode() os.FileMode { return l.mode }

func (l modeLink) Readlink(ctx context.Context) (string, error) {
	to, err := l.Symlink.Readlink(ctx)
	return filepath.ToSlash(to), err
}

// NotWritten is a file of a snapshot that this system cannot hold.
type NotWritten struct {
	Path   string `json:"path"` // a directory ends with a slash, and stands for all in it
	Reason string `json:"reason"`
}

// BadName says why a path, with slashes, cannot be written on this system. It returns
// "" if nothing is wrong with it.
func BadName(rel string) string {
	if runtime.GOOS != "windows" {
		return ""
	}
	for name := range strings.SplitSeq(rel, "/") {
		if why := badOnWindows(name); why != "" {
			return why
		}
		if !filepath.IsLocal(name) { // the other rules depend on the version of Windows
			return "the name has a special meaning on Windows"
		}
	}
	return ""
}

// badOnWindows finds the names that Windows refuses, and those that it takes for
// something else: "a:b" is a hidden part of the file a, and "a." is a.
func badOnWindows(name string) string {
	for _, c := range name {
		if c < ' ' {
			return "Windows does not allow control characters in a name"
		}
		if strings.ContainsRune(`<>:"/\|?*`, c) {
			return "Windows does not allow " + string(c) + " in a name"
		}
	}
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return "Windows does not allow a dot or a space at the end of a name"
	}
	return ""
}

// skipped collects what is not written. The zero value is ready to use.
type skipped struct {
	mu  sync.Mutex
	why map[string]string
}

func (s *skipped) add(rel, why string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.why == nil {
		s.why = map[string]string{}
	}
	s.why[rel] = why
}

// refused takes an error of writing rel, and returns nil if this system cannot hold it.
func (s *skipped) refused(rel string, err error) error {
	if why := refused(err); why != "" {
		s.add(rel, why)
		return nil
	}
	return err
}

// has reports whether rel or a directory above it was skipped.
func (s *skipped) has(rel string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.why[rel]; ok {
		return true
	}
	for d := rel; d != "." && d != "/"; d = path.Dir(d) {
		if _, ok := s.why[d+"/"]; ok {
			return true
		}
	}
	return false
}

func (s *skipped) list() []NotWritten {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []NotWritten{}
	for _, p := range slices.Sorted(maps.Keys(s.why)) {
		out = append(out, NotWritten{p, s.why[p]})
	}
	return out
}

// holdable is a directory of a snapshot without the entries that this system cannot
// hold. Those go to skip.
func holdable(d fs.Directory, skip *skipped) fs.Directory {
	if runtime.GOOS != "windows" {
		return d
	}
	return holdableDir{d, "", skip, BadName}
}

type holdableDir struct {
	fs.Directory
	rel  string
	skip *skipped
	bad  func(name string) string
}

func (d holdableDir) wrap(e fs.Entry) fs.Entry {
	if sub, ok := e.(fs.Directory); ok {
		return holdableDir{sub, path.Join(d.rel, e.Name()), d.skip, d.bad}
	}
	return e
}

func (d holdableDir) Child(ctx context.Context, name string) (fs.Entry, error) {
	if d.bad(name) != "" {
		return nil, fs.ErrEntryNotFound
	}
	e, err := d.Directory.Child(ctx, name)
	if err != nil {
		return nil, err
	}
	return d.wrap(e), nil
}

func (d holdableDir) Iterate(ctx context.Context) (fs.DirectoryIterator, error) {
	it, err := d.Directory.Iterate(ctx)
	if err != nil {
		return nil, err
	}
	return &holdableIter{it, d, map[string]string{}}, nil
}

type holdableIter struct {
	fs.DirectoryIterator
	d    holdableDir
	seen map[string]string // lower case -> name
}

func (i *holdableIter) Next(ctx context.Context) (fs.Entry, error) {
	for {
		e, err := i.DirectoryIterator.Next(ctx)
		if e == nil || err != nil {
			return nil, err
		}
		why, low := i.d.bad(e.Name()), strings.ToLower(e.Name())
		if other, ok := i.seen[low]; ok && why == "" {
			why = "Windows takes the name for the same as " + other
		}
		if why == "" {
			i.seen[low] = e.Name()
			return i.d.wrap(e), nil
		}
		rel := path.Join(i.d.rel, e.Name())
		if e.IsDir() {
			rel += "/"
		}
		i.d.skip.add(rel, why)
	}
}
