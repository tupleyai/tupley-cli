package cli_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// init and doctor say that the default store goes with the home directory, and the
// command they give works as it is written.
func TestStoreLocationNotice(t *testing.T) {
	t.Parallel()
	p := newPlace(t, map[string]string{"README.md": "hi", "a.txt": "1"})
	out := p.m.ok(p.ws, "init", "--agent", "claude-code")
	first := regexp.MustCompile(`ses_\w+`).FindString(out)
	if !strings.Contains(out, "If your home directory is deleted") || !strings.Contains(out, "--bucket s3://BUCKET/tupley") {
		t.Fatalf("init:\n%s", out)
	}
	line := regexp.MustCompile(`rm -r \.tupley(?: &&|;) tupley init --dir (\S+)`).FindStringSubmatch(out)
	if doc := p.m.ok(p.ws, "doctor"); line == nil || !strings.Contains(doc, "store location") || !strings.Contains(doc, line[0]) {
		t.Fatalf("command %q, doctor:\n%s", line, doc)
	}

	disk := filepath.Join(tempDir(t), "tupley")
	bin := tempDir(t)
	if err := os.Symlink(binary, filepath.Join(bin, filepath.Base(binary))); err != nil {
		t.Fatal(err)
	}
	env := append(append(homeEnv(p.m.home), "PATH="+bin+string(os.PathListSeparator)+systemPath), p.m.env...)
	cmd := exec.Command("sh", "-c", strings.Replace(line[0], line[1], disk, 1))
	if runtime.GOOS == "windows" {
		cmd = exec.Command("powershell", "-NoProfile", "-Command", strings.Replace(line[0], line[1], disk, 1))
		env = append(os.Environ(), env...)
	}
	cmd.Dir, cmd.Env = p.ws, env
	b, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(b), "Passphrase (shown once)") || strings.Contains(string(b), "home directory") {
		t.Fatalf("%v\n%s", err, b)
	}
	p.write("a.txt", "2")
	p.m.save(p.ws)
	if doc := p.m.ok(p.ws, "doctor"); strings.Contains(doc, "store location") {
		t.Errorf("doctor with --dir:\n%s", doc)
	}
	if out := p.m.ok(p.ws, "log", first, "--dir", filepath.Join(p.m.home, ".tupley/store")); !strings.Contains(out, "before the first call") {
		t.Errorf("the old steps:\n%s", out)
	}
	// Now the home directory can go.
	if err := os.RemoveAll(filepath.Join(p.m.home, ".tupley")); err != nil {
		t.Fatal(err)
	}
	p.write("a.txt", "3")
	p.m.ok(p.ws, "undo", "--yes")
	if got := read(t, p.path("a.txt")); got != "1" {
		t.Errorf("a.txt is %q", got)
	}
}
