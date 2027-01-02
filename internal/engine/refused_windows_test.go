package engine

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// The privilege cannot be taken from the machines that run the tests.
func TestRefused(t *testing.T) {
	link := func(err error) error {
		return fmt.Errorf("error creating symlink: %w", &os.LinkError{Op: "symlink", Old: "a", New: "b", Err: err})
	}
	var skip skipped
	if err := skip.refused("dir/link", link(windows.ERROR_PRIVILEGE_NOT_HELD)); err != nil {
		t.Errorf("the rest would not be restored: %v", err)
	}
	if n := skip.list(); len(n) != 1 || n[0].Path != "dir/link" || !strings.Contains(n[0].Reason, "Developer Mode or an administrator") {
		t.Errorf("%+v", n)
	}
	if err := skip.refused("x", link(windows.ERROR_ACCESS_DENIED)); err == nil || skip.has("x") {
		t.Error("another error was swallowed")
	}
	if err := skip.refused("y", nil); err != nil || skip.has("y") {
		t.Error("success was taken for a failure")
	}
}
