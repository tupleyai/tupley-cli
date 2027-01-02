package app

import (
	"os"
	"strings"
	"testing"
)

func TestInspectSelf(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	line, got, err := inspect(uint32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	if argv := splitWindows(line); len(argv) != len(os.Args) || argv[0] != os.Args[0] {
		t.Errorf("command line %q, arguments %q", line, os.Args)
	}
	if !within(realPath(got), realPath(dir)) || strings.HasSuffix(got, `\`) {
		t.Errorf("directory %q, want %q", got, dir)
	}
}
