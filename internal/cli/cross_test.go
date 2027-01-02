package cli_test

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/tupleyai/tupley-cli/internal/app"
)

// These tests are one session that moves between machines with different systems: the
// first saves, the second restores and goes on, the third restores that. CI runs each on
// another runner and carries the directory over. By hand, on one system:
//
//	for t in First Second Third; do TUPLEY_TEST_CROSS=/tmp/cross go test -count=1 -run TestCross$t ./internal/cli; done

type crossing struct {
	Session string
	From    string // the system of the first machine
}

func crossDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("TUPLEY_TEST_CROSS")
	if dir == "" {
		t.Skip("set TUPLEY_TEST_CROSS to a directory that is carried from one system to the next")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func crossMachine(t *testing.T, dir string) (m *machine, c crossing) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "crossing.json"))
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil {
		t.Fatal(err)
	}
	return newMachine(t, "TUPLEY_PASSPHRASE=not-a-secret-only-a-test"), c
}

// Names that Windows refuses, or takes for another: "a:b.txt" for a part of a file a,
// "dot." for dot, and "readme" for README, which is there too. A directory ends with a slash.
var onlyElsewhere = []string{"a:b.txt", "back\\slash.txt", "dir/what?.txt", "dot.", "q:dir/", `quote"d.txt`, "readme"}

var crossFiles = map[string]string{
	"run.sh":                         "#!/bin/sh\necho two\n",
	"private.txt":                    "private",
	"fixed.txt":                      "read-only",
	"dir/plain.txt":                  "plain",
	"dir/\u00fcber \u6587\u4ef6.txt": "not ASCII",
	"README":                         "upper case",
}

var crossLinks = map[string]string{"to-file": "dir/plain.txt", "to-dir": "dir", "dir/up": "../run.sh"}

func TestCrossFirst(t *testing.T) {
	dir := crossDir(t)
	m := newMachine(t, "TUPLEY_PASSPHRASE=not-a-secret-only-a-test")
	ws := tempDir(t)
	modes := map[string]fs.FileMode{"run.sh": 0o755, "private.txt": 0o600, "fixed.txt": 0o444}
	for p, data := range crossFiles {
		mode := modes[p]
		if mode == 0 {
			mode = 0o644
		}
		write(t, filepath.Join(ws, p), data, mode)
	}
	write(t, filepath.Join(ws, "run.sh"), "#!/bin/sh\necho one\n", 0o755)
	for p, to := range crossLinks {
		if err := os.Symlink(filepath.FromSlash(to), filepath.Join(ws, p)); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.GOOS == "linux" {
		for _, p := range onlyElsewhere {
			if strings.HasSuffix(p, "/") {
				p += "inside.txt"
			}
			write(t, filepath.Join(ws, p), "only elsewhere", 0o644)
		}
	}
	c := crossing{m.init(ws, "--dir", filepath.Join(dir, "store"), "--agent", "generic"), runtime.GOOS}
	m.save(ws)
	write(t, filepath.Join(ws, "run.sh"), crossFiles["run.sh"], 0o755)
	if s := m.save(ws); s.Step != 2 || !slices.Equal(s.ChangedFiles, []string{"run.sh"}) {
		t.Errorf("step %d changed %v", s.Step, s.ChangedFiles)
	}
	b, _ := json.Marshal(c)
	write(t, filepath.Join(dir, "crossing.json"), string(b), 0o644)
}

// crossCheck compares a workspace with what the first machine saved.
func crossCheck(t *testing.T, ws, script string) {
	t.Helper()
	for p, want := range crossFiles {
		if p == "run.sh" {
			want = script
		}
		if got := read(t, filepath.Join(ws, p)); got != want {
			t.Errorf("%s is %q, want %q", p, got, want)
		}
	}
	for p, want := range crossLinks {
		to, err := os.Readlink(filepath.Join(ws, p))
		if err != nil || filepath.ToSlash(to) != want {
			t.Errorf("%s leads to %q, %v, want %q", p, to, err, want)
		}
	}
	if got := read(t, filepath.Join(ws, "to-file")); got != crossFiles["dir/plain.txt"] {
		t.Errorf("through the link: %q", got)
	}
	if got := read(t, filepath.Join(ws, "to-dir/plain.txt")); got != crossFiles["dir/plain.txt"] {
		t.Errorf("through the link to a directory: %q", got)
	}
}

func crossModes(t *testing.T, ws string, want map[string]fs.FileMode) {
	t.Helper()
	for p, mode := range want {
		if st, err := os.Stat(filepath.Join(ws, p)); err != nil || st.Mode().Perm() != mode {
			t.Errorf("%s: %v %v, want %v", p, st.Mode(), err, mode)
		}
	}
}

func TestCrossSecond(t *testing.T) {
	dir := crossDir(t)
	m, c := crossMachine(t, dir)
	ws, store := tempDir(t), filepath.Join(dir, "store")
	lost := c.From == "linux" && runtime.GOOS == "windows"
	// named checks that a message names every file that is missing here, with a reason.
	named := func(what, out string) {
		t.Helper()
		for _, p := range onlyElsewhere {
			if has := strings.Contains(out, "  "+p+": "); has != lost {
				t.Errorf("%s names %s: %v\n%s", what, p, has, out)
			}
		}
	}

	out := m.ok(ws, "restore", c.Session, "--dir", store)
	t.Log(out)
	named("restore", out)
	crossCheck(t, ws, crossFiles["run.sh"])
	for _, p := range []string{"a", "dot", "q"} { // what Windows would make of such a name
		if _, err := os.Lstat(filepath.Join(ws, p)); err == nil {
			t.Errorf("%s was made", p)
		}
	}
	if c.From == "windows" && runtime.GOOS != "windows" {
		crossModes(t, ws, map[string]fs.FileMode{"run.sh": 0o644, "private.txt": 0o644, "fixed.txt": 0o444, "dir": 0o755, "dir/plain.txt": 0o644})
	}
	var res app.RestoreResult
	m.json(&res, tempDir(t), "restore", c.Session, "--dir", store, "--step", "1")
	var not []string
	for _, n := range res.NotWritten {
		if n.Reason == "" {
			t.Errorf("no reason for %s", n.Path)
		}
		not = append(not, n.Path)
	}
	if want := onlyElsewhere; lost && !slices.Equal(not, want) || !lost && not != nil {
		t.Errorf("not written: %q, want %q", not, want)
	}

	// Going on here must not make a change of every file whose mode Windows has not.
	s := m.save(ws)
	var want []string
	if lost {
		for _, p := range onlyElsewhere {
			if strings.HasSuffix(p, "/") {
				p += "inside.txt"
			}
			want = append(want, p)
		}
	}
	if !slices.Equal(s.ChangedFiles, want) {
		t.Errorf("step %d changed %q, want %q", s.Step, s.ChangedFiles, want)
	}
	if lost {
		out = m.ok(ws, "recover", "a:b.txt", "--to", "ab.txt", "--apply")
		if got := read(t, filepath.Join(ws, "ab.txt")); got != "only elsewhere" {
			t.Errorf("recovered %q\n%s", got, out)
		}
		m.fails("Windows does not allow : in a name", ws, "recover", "a:b.txt", "--apply")
		os.Remove(filepath.Join(ws, "ab.txt"))
	}
	out = m.ok(ws, "rewind", "1", "--dry-run")
	named("rewind --dry-run", out)
	if !strings.Contains(out, "change back  run.sh\n") || strings.Contains(out, "plain.txt") {
		t.Errorf("the plan is\n%s", out)
	}
	out = m.ok(ws, "rewind", "1", "--yes")
	t.Log(out)
	named("rewind", out)
	crossCheck(t, ws, "#!/bin/sh\necho one\n")
	out = m.ok(ws, "rewind", "2", "--yes")
	named("rewind", out)
	crossCheck(t, ws, crossFiles["run.sh"])

	// Forcing it over a workspace leaves the same.
	m.ok(ws, "restore", c.Session, "--dir", store, "--step", "1", "--force")
	crossCheck(t, ws, "#!/bin/sh\necho one\n")
	f, err := os.OpenFile(filepath.Join(ws, "run.sh"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("echo three\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	write(t, filepath.Join(ws, "new.txt"), "from the second machine", 0o644)
	m.save(ws)
}

func TestCrossThird(t *testing.T) {
	dir := crossDir(t)
	m, c := crossMachine(t, dir)
	ws, store := tempDir(t), filepath.Join(dir, "store")
	t.Log(m.ok(ws, "restore", c.Session, "--dir", store))
	crossCheck(t, ws, "#!/bin/sh\necho one\necho three\n")
	if got := read(t, filepath.Join(ws, "new.txt")); got != "from the second machine" {
		t.Errorf("new.txt is %q", got)
	}
	if c.From != "windows" && runtime.GOOS != "windows" { // the second machine kept what it could not show
		crossModes(t, ws, map[string]fs.FileMode{"run.sh": 0o755, "private.txt": 0o600, "fixed.txt": 0o444, "dir": 0o755, "new.txt": 0o644})
	}
	if c.From == "linux" && runtime.GOOS == "linux" {
		old := tempDir(t)
		m.ok(old, "restore", c.Session, "--dir", store, "--step", "2")
		for _, p := range onlyElsewhere {
			if strings.HasSuffix(p, "/") {
				p += "inside.txt"
			}
			if got := read(t, filepath.Join(old, p)); got != "only elsewhere" {
				t.Errorf("%s in step 2 is %q", p, got)
			}
		}
	}
}
