package retryfs

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A reader that closes the file soon must not make a save fail.
func TestRenameOverOpenFile(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "new"), filepath.Join(dir, "head")
	for name, data := range map[string]string{from: "new", to: "old"} {
		if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(to)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(100*time.Millisecond, func() { f.Close() })
	if err := Rename(from, to); err != nil {
		t.Fatal(err)
	}
	if b, err := ReadFile(to); err != nil || string(b) != "new" {
		t.Errorf("%q %v", b, err)
	}
	if f, err = os.Open(to); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(100*time.Millisecond, func() { f.Close() })
	if err := Remove(to); err != nil {
		t.Fatal(err)
	}
}
