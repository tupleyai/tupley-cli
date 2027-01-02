package cli_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tupleyai/tupley-cli/internal/app"
)

// place is a workspace with a git repository and an agent.
type place struct {
	t  *testing.T
	m  *machine
	ws string
	k  *talk
}

func newPlace(t *testing.T, start map[string]string) *place {
	t.Helper()
	p := &place{t: t, m: newMachine(t, noAgentEnv...), ws: tempDir(t)}
	for name, data := range start {
		p.write(name, data)
	}
	p.git("init", "-q", "-b", "main")
	p.git("add", "README.md")
	p.git("commit", "-q", "-m", "start")
	p.k = newTalk(t, p.m, "claude-code", p.ws, agentID)
	return p
}

// init sets Tupley up, which saves step 1.
func (p *place) init(flags ...string) *place {
	p.t.Helper()
	p.m.init(p.ws, flags...)
	if n := len(rewindSteps(p.t, p.m, p.ws)); n != 1 {
		p.t.Fatalf("%d steps after init", n)
	}
	return p
}

func (p *place) path(name string) string { return filepath.Join(p.ws, name) }

func (p *place) write(name, data string) {
	p.t.Helper()
	write(p.t, p.path(name), data, 0o644)
}

func (p *place) rm(name string) {
	p.t.Helper()
	if err := os.RemoveAll(p.path(name)); err != nil {
		p.t.Fatal(err)
	}
}

func (p *place) mv(from, to string) {
	p.t.Helper()
	if err := os.Rename(p.path(from), p.path(to)); err != nil {
		p.t.Fatal(err)
	}
}

func (p *place) git(args ...string) string {
	p.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", p.ws, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = append(os.Environ(), "HOME="+p.m.home, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		p.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// save is a step without an agent.
func (p *place) save() int { return p.m.save(p.ws, "--trigger", "tool", "--tool", "Bash").Step }

// all is every entry of the workspace with its times, git's own files included, and
// the agent's session file. Of .tupley only the leftovers of recover matter.
func (p *place) all() map[string]string {
	p.t.Helper()
	out := tree(p.t, p.ws, ".tupley")
	for f, v := range tree(p.t, p.path(".tupley")) {
		if strings.Contains(f, "recover") {
			out[".tupley/"+f] = v
		}
	}
	out["the session file"] = p.k.text()
	return out
}

// store is the storage of the machine.
func (p *place) store() map[string]string { return tree(p.t, filepath.Join(p.m.home, ".tupley/store")) }

func (p *place) recover(args ...string) (r app.RecoverResult) {
	p.t.Helper()
	p.m.json(&r, p.ws, append([]string{"recover"}, args...)...)
	return r
}

const secretValue = "TOKEN=do-not-print-this-91"

// Recover brings one file back, shows it first, and leaves everything else alone.
func TestRecover(t *testing.T) {
	t.Parallel()
	p := newPlace(t, map[string]string{"README.md": "hi", "app.txt": "one", "conf/deep/app.toml": secretValue})
	os.Chmod(p.path("conf/deep/app.toml"), 0o640)
	os.Chmod(p.path("conf/deep"), 0o750)
	fileMode, deepMode, confMode := os.FileMode(0o640), os.FileMode(0o750), os.FileMode(0o755)
	saved := fileMode
	if runtime.GOOS == "windows" { // knows only read-only or not, and the step has the usual mode
		saved = 0o644
		fileMode, deepMode, confMode = 0o666, 0o777, 0o777
	}
	p.init()
	p.k.call("toolu_a", func() { p.rm("conf"); p.write("app.txt", "two") })
	p.git("add", "app.txt")
	p.k.call("toolu_b", func() { p.write("app.txt", "three") })
	last := rewindSteps(t, p.m, p.ws)
	before, store := p.all(), p.store()

	// The preview writes nothing at all.
	out := p.m.ok(p.ws, "recover", "conf/deep/app.toml", "--from", "1")
	for _, want := range []string{"conf/deep/app.toml from step 1", fmt.Sprintf("mode %04o", saved), "does not exist now", "new directory conf/deep", "all other files, the git HEAD and index, the agent's conversation", "nothing was written", "tupley recover conf/deep/app.toml --from 1 --apply"} {
		if !strings.Contains(out, want) {
			t.Errorf("the preview does not say %q:\n%s", want, out)
		}
	}
	sameTree(t, "after the preview", p.all(), before)

	out += p.m.ok(p.ws, "recover", "conf/deep/app.toml", "--from", "1", "--apply")
	for _, want := range []string{"brought back conf/deep/app.toml", "still has the old state", "Read it again before you use or change it"} {
		if !strings.Contains(out, want) {
			t.Errorf("recover does not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "do-not-print") {
		t.Errorf("the content is in the output:\n%s", out)
	}
	if got := read(t, p.path("conf/deep/app.toml")); got != secretValue {
		t.Errorf("content: %q", got)
	}
	for name, want := range map[string]os.FileMode{"conf/deep/app.toml": fileMode, "conf/deep": deepMode, "conf": confMode} {
		if st, err := os.Stat(p.path(name)); err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want mode %o", name, st, err, want)
		}
	}
	// Everything else, times included: the files, .git with HEAD and the index, and
	// the conversation. And no step was made or changed.
	after := p.all()
	for _, n := range []string{"conf", "conf/deep", "conf/deep/app.toml"} {
		if after[n] == "" {
			t.Errorf("%s is missing", n)
		}
		delete(after, n)
	}
	sameTree(t, "after recover", after, before)
	sameTree(t, "store after recover", p.store(), store)

	// A second time there is nothing to do, and nothing is replaced.
	if r := p.recover("conf/deep/app.toml", "--from", "1"); !r.Exists || !r.SameContent || r.Written {
		t.Errorf("again: %+v", r)
	}
	p.m.fails("never replaces a file", p.ws, "recover", "conf/deep/app.toml", "--from", "1", "--apply")
	p.write("conf/deep/app.toml", "mine")
	p.m.fails("never replaces a file", p.ws, "recover", "conf/deep/app.toml", "--from", "1", "--apply")
	if r := p.recover("conf/deep/app.toml", "--from", "1"); !r.Exists || r.SameContent {
		t.Errorf("another content: %+v", r)
	}
	if got := read(t, p.path("conf/deep/app.toml")); got != "mine" {
		t.Errorf("the file was replaced: %q", got)
	}
	// But a copy can go next to it.
	if r := p.recover("conf/deep/app.toml", "--from", "1", "--to", "conf/old.toml", "--apply"); !r.Written || r.To != "conf/old.toml" {
		t.Errorf("--to: %+v", r)
	}
	if got := read(t, p.path("conf/old.toml")); got != secretValue {
		t.Errorf("the copy: %q", got)
	}

	// The history goes on, and the old steps are what they were.
	p.k.call("toolu_c", func() {})
	steps := rewindSteps(t, p.m, p.ws)
	if len(steps) != len(last)+1 || !strings.Contains(strings.Join(steps[len(steps)-1].ChangedFiles, " "), "conf/old.toml") {
		t.Fatalf("the save after it: %+v", steps[len(steps)-1])
	}
	for i := range last {
		if steps[i].Snapshots["workspace"] != last[i].Snapshots["workspace"] {
			t.Errorf("step %d has another snapshot now", i+1)
		}
	}
	p.rm("conf")
	if r := p.recover("conf/deep/app.toml", "--apply"); r.Step != len(steps) { // the last one that has it
		t.Errorf("without --from: %+v", r)
	}
	if got := read(t, p.path("conf/deep/app.toml")); got != "mine" {
		t.Errorf("from the last step: %q", got)
	}
	p.rm("conf")
	p.recover("conf/deep/app.toml", "--from", "1", "--apply")
	if got := read(t, p.path("conf/deep/app.toml")); got != secretValue {
		t.Errorf("from step 1 again: %q", got)
	}
}

// A recovered file is a change after the last call, so an undo at once deletes it
// again. The undo says so first, and recover and the docs warn of it.
func TestUndoAfterRecover(t *testing.T) {
	t.Parallel()
	start := func() *place {
		p := newPlace(t, map[string]string{"README.md": "hi", "app.txt": "one", "local.json": "mine"}).init()
		p.k.full("toolu_a", func() { p.rm("local.json") })        // 2
		p.k.full("toolu_b", func() { p.write("app.txt", "two") }) // 3
		if out := p.m.ok(p.ws, "recover", "local.json", "--apply"); !strings.Contains(out, "deletes it again") {
			t.Errorf("recover does not warn:\n%s", out)
		}
		return p
	}
	is := func(p *place, what, local, app string) {
		t.Helper()
		if got := read(t, p.path("local.json")) + ", " + read(t, p.path("app.txt")); got != local+", "+app {
			t.Errorf("%s: %s", what, got)
		}
	}
	const gone = "<local.json is missing>"

	p := start()
	if out := p.m.ok(p.ws, "undo", "--dry-run"); !strings.Contains(out, "delete       local.json") {
		t.Errorf("the list of undo:\n%s", out)
	}
	is(p, "dry run", "mine", "two")
	p.m.ok(p.ws, "undo", "--yes")
	is(p, "undo at once", gone, "one")
	p.m.ok(p.ws, "recover", "local.json", "--apply") // from the step before the undo
	is(p, "recovered again", "mine", "one")

	// After one more call the file is in the step before that call.
	p = start()
	p.k.full("toolu_c", func() { p.write("app.txt", "three") })
	if out := p.m.ok(p.ws, "undo", "--dry-run"); strings.Contains(out, "local.json") {
		t.Errorf("the list of undo after another call:\n%s", out)
	}
	p.m.ok(p.ws, "undo", "--yes")
	is(p, "undo after another call", "mine", "two")

	// If the last call deleted it, undo has nothing to delete.
	p = newPlace(t, map[string]string{"README.md": "hi", "app.txt": "one", "local.json": "mine"}).init()
	p.k.full("toolu_a", func() { p.rm("local.json") })
	p.m.ok(p.ws, "recover", "local.json", "--apply")
	p.m.ok(p.ws, "undo", "--yes")
	is(p, "the last call deleted it", "mine", "one")
}

// Recover refuses what is not a plain file of the workspace, and leaves it as it was.
func TestRecoverRefuses(t *testing.T) {
	t.Parallel()
	p := newPlace(t, map[string]string{"README.md": "hi", "a/b.txt": "b", "a/c.txt": "c", "gone.txt": "gone", "dir/x": "x"})
	outside := tempDir(t)
	os.Symlink("README.md", p.path("link"))
	p.init()
	p.rm("a")
	p.rm("link")
	p.rm("gone.txt")
	os.Symlink(outside, p.path("out"))
	os.Symlink(outside, p.path("a")) // where a/b.txt was
	p.write("plain", "a file")
	os.Mkdir(p.path("locked"), 0o555)
	t.Cleanup(func() { os.Chmod(p.path("locked"), 0o755) })
	before := p.all()
	absolute := filepath.Join(outside, "x") // with a drive on Windows

	for _, c := range []struct {
		want string
		args []string
	}{
		{"absolute path", []string{"/etc/hosts"}},
		{"absolute path", []string{"gone.txt", "--to", "/tmp/x"}},
		{"absolute path", []string{absolute}},
		{"absolute path", []string{"gone.txt", "--to", absolute}},
		{"\"..\"", []string{"../x"}},
		{"\"..\"", []string{"dir/../gone.txt"}},
		{"\"..\"", []string{"gone.txt", "--to", "../x"}},
		{"is missing", []string{"."}},
		{"is a link now", []string{"a/b.txt"}},
		{"is a link now", []string{"gone.txt", "--to", "out/x"}},
		{"is a file now", []string{"gone.txt", "--to", "plain/x"}},
		{"not a regular file", []string{"link"}},
		{"not a regular file", []string{"dir"}},
		{"does not have nope.txt", []string{"nope.txt"}},
		{"directory of git", []string{".git/config"}},
		{"directory of git", []string{"gone.txt", "--to", ".git/hooks/pre-commit"}},
		{"directory of git", []string{"gone.txt", "--to", ".GIT/hooks/pre-commit"}},
		{"directory of git", []string{"gone.txt", "--to", "dir/.git/config"}},
		{"directory of git", []string{"gone.txt", "--to", ".tupley/config.json"}},
		{"never replaces", []string{"gone.txt", "--to", "plain"}},
		{"never replaces", []string{"gone.txt", "--to", "dir"}},
		{"never replaces", []string{"gone.txt", "--to", "out"}},
		{"permission denied", []string{"gone.txt", "--to", "locked/x"}},
		{"permission denied", []string{"gone.txt", "--to", "locked/new/x"}},
		{"steps 1 to 1, not 9", []string{"gone.txt", "--from", "9"}},
		{"number of a step", []string{"gone.txt", "--from", "0"}},
	} {
		if c.want == "permission denied" && runtime.GOOS == "windows" {
			continue // a directory there cannot be locked with a mode
		}
		args := append([]string{"recover", "--apply"}, c.args...)
		if !strings.Contains(strings.Join(args, " "), "--from") {
			args = append(args, "--from", "1")
		}
		p.m.fails(c.want, p.ws, args...)
		sameTree(t, strings.Join(args, " "), p.all(), before)
	}
	if left := tree(t, outside); len(left) != 0 {
		t.Errorf("written outside of the workspace: %v", left)
	}
}

// If the storage lost or damaged a part, recover says so and writes nothing.
func TestRecoverFromDamagedStorage(t *testing.T) {
	t.Parallel()
	damage := map[string]func(p *place, store string){
		"no step record": func(p *place, store string) { p.each(store, "steps/000001.json", os.Remove) },
		"broken step record": func(p *place, store string) {
			p.each(store, "steps/000001.json", func(f string) error { return os.WriteFile(f, []byte(`{"step":`), 0o600) })
		},
		"no data": func(p *place, store string) { p.each(store, "/repo/p/", os.Remove) },
		"broken data": func(p *place, store string) {
			p.each(store, "/repo/p/", func(f string) error {
				b, err := os.ReadFile(f)
				for i := range b {
					b[i] ^= 0x5a
				}
				os.Chmod(f, 0o600)
				return errors.Join(err, os.WriteFile(f, b, 0o600))
			})
		},
	}
	for name, do := range damage {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPlace(t, map[string]string{"README.md": "hi", "conf/app.toml": random(4, 200<<10)}).init()
			p.rm("conf")
			p.write("other.txt", "x")
			p.save()
			before := p.all()
			os.RemoveAll(filepath.Join(p.m.home, ".tupley/cache"))
			do(p, filepath.Join(p.m.home, ".tupley/store"))
			r := p.m.exec(p.ws, "", "recover", "conf/app.toml", "--from", "1", "--apply")
			if r.code == 0 || r.err == "" {
				t.Errorf("recover did not fail: %+v", r)
			}
			sameTree(t, "after the failure", p.all(), before)
			t.Log(strings.TrimSpace(r.err))
		})
	}
}

// each calls fn with the files of a directory whose path contains a text.
func (p *place) each(dir, has string, fn func(string) error) {
	p.t.Helper()
	n := 0
	for f, v := range tree(p.t, dir) {
		if strings.HasPrefix(v, "-") && strings.Contains("/"+f, has) {
			if err := fn(filepath.Join(dir, f)); err != nil {
				p.t.Fatal(err)
			}
			n++
		}
	}
	if n == 0 {
		p.t.Fatalf("nothing matches %s", has)
	}
}

// Which secret files can be recovered is decided when a step is saved.
func TestRecoverSecrets(t *testing.T) {
	t.Parallel()
	start := map[string]string{"README.md": "hi", ".env": secretValue, "tls/a.pem": secretValue, "b.key": secretValue, "node_modules/x/i.js": "dep"}
	secrets := []string{".env", "tls/a.pem", "b.key"}
	gone := func(p *place) {
		for _, f := range append(secrets, "node_modules") {
			p.rm(f)
		}
	}
	// The local store has them all; no other directory or passphrase is needed.
	p := newPlace(t, start).init()
	gone(p)
	p.save()
	for _, f := range secrets {
		if out := p.m.ok(p.ws, "recover", f, "--apply"); strings.Contains(out, "do-not-print") {
			t.Errorf("%s: the content is in the output:\n%s", f, out)
		}
		if got := read(t, p.path(f)); got != secretValue {
			t.Errorf("%s: %q", f, got)
		}
	}
	p.m.fails("no step has a file node_modules/x/i.js", p.ws, "recover", "node_modules/x/i.js")

	// Another directory skips them, and --include-secrets does not change old steps.
	p = newPlace(t, start).init("--dir", tempDir(t))
	p.m.ok(p.ws, "init", "--include-secrets")
	p.save()
	gone(p)
	for _, f := range secrets {
		p.m.fails("step 1 does not have "+f+"; the last step that has it is 2", p.ws, "recover", f, "--from", "1")
		if r := p.recover(f, "--apply"); r.Step != 2 || read(t, p.path(f)) != secretValue {
			t.Errorf("%s after --include-secrets: %+v", f, r)
		}
	}
}
