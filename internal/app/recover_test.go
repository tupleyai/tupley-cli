package app

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// What happens to a workspace while recover writes to it: whatever appears there
// stays, and nothing half done is left.
func TestPlaceFileWhileOthersWrite(t *testing.T) {
	put := func(t *testing.T, name, data string) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o755), os.WriteFile(name, []byte(data), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	outside := t.TempDir()
	for name, c := range map[string]struct {
		rel       string
		missing   []string
		meanwhile func(t *testing.T, ws string) // while the content is read
		fail      error
		want      map[string]string
		wantErr   error
	}{
		"nothing":             {"a/b/f", []string{"a", "a/b"}, nil, nil, map[string]string{"a/b/f": "content"}, nil},
		"the file appears":    {"f", nil, func(t *testing.T, ws string) { put(t, ws+"/f", "theirs") }, nil, map[string]string{"f": "theirs"}, ErrTargetExists},
		"the read fails":      {"a/f", []string{"a"}, nil, io.ErrUnexpectedEOF, map[string]string{}, io.ErrUnexpectedEOF},
		"a directory appears": {"a/f", []string{"a"}, func(t *testing.T, ws string) { put(t, ws+"/a/g", "theirs") }, nil, map[string]string{"a/g": "theirs"}, os.ErrExist},
		"a link appears": {"a/f", nil, func(t *testing.T, ws string) {
			if err := os.Symlink(outside, ws+"/a"); err != nil {
				t.Fatal(err)
			}
		}, nil, map[string]string{"a": ""}, errAny},
	} {
		t.Run(name, func(t *testing.T) {
			ws := t.TempDir()
			root, err := os.OpenRoot(ws)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			err = placeFile(root, c.rel, c.missing, 0o600, func(string) os.FileMode { return 0o755 }, func(w io.Writer) error {
				io.WriteString(w, "content")
				if c.meanwhile != nil {
					c.meanwhile(t, ws)
				}
				return c.fail
			})
			if c.wantErr == nil && err != nil || c.wantErr != nil && (err == nil || c.wantErr != errAny && !errors.Is(err, c.wantErr)) {
				t.Errorf("error %v, want %v", err, c.wantErr)
			}
			got := map[string]string{}
			filepath.WalkDir(ws, func(p string, d fs.DirEntry, err error) error {
				if rel, _ := filepath.Rel(ws, p); err == nil && !d.IsDir() {
					b, _ := os.ReadFile(p)
					got[filepath.ToSlash(rel)] = string(b)
				}
				return err
			})
			if len(got) != len(c.want) {
				t.Errorf("files: %v, want %v", got, c.want)
			}
			for p, w := range c.want {
				if g, ok := got[p]; !ok || g != w {
					t.Errorf("%s: %q, want %q", p, g, w)
				}
			}
			if left, _ := os.ReadDir(outside); len(left) > 0 {
				t.Errorf("written outside: %v", left)
			}
		})
	}
}

var errAny = errors.New("any error")

// Where hard links do not work the file is copied, and still replaces nothing.
func TestCopyNew(t *testing.T) {
	ws := t.TempDir()
	root, err := os.OpenRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	from, err := root.OpenFile("from", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	io.WriteString(from, "content")
	if err := copyNew(root, from, "to", 0o640); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "to")); string(b) != "content" {
		t.Errorf("content %q", b)
	}
	if st, _ := os.Stat(filepath.Join(ws, "to")); runtime.GOOS != "windows" && st.Mode().Perm() != 0o640 { // no such bits there
		t.Errorf("mode %v", st.Mode())
	}
	if err := copyNew(root, from, "to", 0o640); !errors.Is(err, ErrTargetExists) {
		t.Errorf("a second time: %v", err)
	}
}
