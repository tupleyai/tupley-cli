package engine

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/localfs"
	"github.com/kopia/kopia/fs/virtualfs"
	"github.com/kopia/kopia/repo"
)

func TestBadOnWindows(t *testing.T) {
	for name, bad := range map[string]bool{
		"a.txt": false, ".hidden": false, "a b": false, "\u6587\u4ef6": false, "a'b;c=d%$&": false,
		"a:b.txt": true, `quote"d.txt`: true, "a\nb": true, `a\b`: true, "what?": true, "a*": true, "<a>": true, "a|b": true,
		"dot.": true, "space ": true, "..": true,
	} {
		if why := badOnWindows(name); (why != "") != bad {
			t.Errorf("%q: %q", name, why)
		}
	}
	if runtime.GOOS == "windows" {
		for rel, bad := range map[string]bool{"a/b.txt": false, "NUL": true, "dir/COM1": true, "a:b/c": true} {
			if why := BadName(rel); (why != "") != bad {
				t.Errorf("%q: %q", rel, why)
			}
		}
	} else if why := BadName(`a:b/NUL`); why != "" {
		t.Errorf("a name that is fine here: %s", why)
	}
}

type withMode struct {
	fs.Entry
	mode os.FileMode
}

func (e withMode) Mode() os.FileMode { return e.mode }

func TestModeFromWindows(t *testing.T) {
	const dir, link = os.ModeDir, os.ModeSymlink
	for _, c := range []struct{ now, last, want os.FileMode }{
		{0o666, 0, 0o644}, {0o444, 0, 0o444}, {dir | 0o777, 0, dir | 0o755}, {dir | 0o555, 0, dir | 0o755}, {link | 0o666, 0, link | 0o777},
		{0o666, 0o755, 0o755}, {0o666, 0o600, 0o600}, {0o444, 0o500, 0o500}, {dir | 0o777, dir | 0o700, dir | 0o700},
		{0o666, 0o500, 0o644}, {0o444, 0o755, 0o444}, {0o666, dir | 0o755, 0o644},
	} {
		var last fs.Entry
		if c.last != 0 {
			last = withMode{mode: c.last}
		}
		if got := modeFromWindows(c.now, last); got != c.want {
			t.Errorf("%v after %v: %v, want %v", c.now, c.last, got, c.want)
		}
	}
}

// A snapshot with names of another system, which a disk of this one may not hold.
func TestHoldable(t *testing.T) {
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(src, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	file := func(name string) fs.Entry {
		e, err := localfs.NewEntry(src)
		if err != nil {
			t.Fatal(err)
		}
		return namedFile{e.(fs.File), name}
	}
	root := virtualfs.NewStaticDirectory("workspace", []fs.Entry{
		file("A"), file("a"), file("b:c"), file("ok"),
		virtualfs.NewStaticDirectory("dir", []fs.Entry{file("fine"), file("no?")}),
		virtualfs.NewStaticDirectory("gone.", []fs.Entry{file("fine")}),
	})
	var skip skipped
	var got []string
	var walk func(d fs.Directory, rel string) error
	walk = func(d fs.Directory, rel string) error {
		return fs.IterateEntries(ctx, d, func(_ context.Context, e fs.Entry) error {
			p := path.Join(rel, e.Name())
			if sub, ok := e.(fs.Directory); ok {
				return walk(sub, p)
			}
			got = append(got, p)
			return nil
		})
	}
	if err := walk(holdableDir{root, "", &skip, badOnWindows}, ""); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{"A", "dir/fine", "ok"}; !slices.Equal(got, want) {
		t.Errorf("left: %q, want %q", got, want)
	}
	var names []string
	for _, n := range skip.list() {
		names = append(names, n.Path)
	}
	if want := []string{"a", "b:c", "dir/no?", "gone./"}; !slices.Equal(names, want) {
		t.Errorf("skipped: %q, want %q", names, want)
	}
	for p, want := range map[string]bool{"a": true, "ok": false, "gone./fine": true, "dir/no?": true, "dir/fine": false} {
		if skip.has(p) != want {
			t.Errorf("%s skipped: %v", p, !want)
		}
	}

	if runtime.GOOS != "windows" {
		return // the rest is as on every other system
	}
	k, err := open(t, t.TempDir(), "p", false)
	if err != nil {
		t.Fatal(err)
	}
	res, err := k.write(ctx, func(w repo.RepositoryWriter, out map[string]string) (err error) {
		out[WorkspaceSource], err = k.upload(ctx, w, WorkspaceSource, root, policyTree(nil), nil, true)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	to := t.TempDir()
	names = nil
	opts := RestoreOptions{NotWritten: func(_ string, n NotWritten) { names = append(names, n.Path) }}
	if err := k.Restore(ctx, res.Snapshots[WorkspaceSource], map[string]string{WorkspaceSource: to}, opts); err != nil {
		t.Fatal(err)
	}
	if want := []string{"a", "b:c", "dir/no?", "gone./"}; !slices.Equal(names, want) {
		t.Errorf("restore skipped %q, want %q", names, want)
	}
	if b, err := os.ReadFile(filepath.Join(to, "dir/fine")); string(b) != "data" {
		t.Errorf("dir/fine: %q %v", b, err)
	}
}
