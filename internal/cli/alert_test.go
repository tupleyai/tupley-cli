package cli_test

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

// stopAsInstalled runs the hook of the end of a turn exactly as the agent does, with
// the command from its settings, and returns what the agent would read.
func (p *place) stopAsInstalled() string {
	p.t.Helper()
	var f struct {
		Hooks map[string][]struct{ Hooks []struct{ Command string } }
	}
	if err := json.Unmarshal([]byte(read(p.t, p.path(".claude/settings.local.json"))), &f); err != nil {
		p.t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", f.Hooks["Stop"][0].Hooks[0].Command)
	cmd.Dir = p.ws
	cmd.Env = append([]string{"HOME=" + p.m.home, "PATH=" + systemPath}, p.m.env...)
	cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"session_id":"%s","transcript_path":"%s","cwd":"%s","hook_event_name":"Stop"}`, p.k.id, p.k.file, p.ws))
	out, err := cmd.Output()
	if err != nil {
		p.t.Fatal(err)
	}
	if len(out) == 0 {
		return ""
	}
	var msg map[string]string
	if err := json.Unmarshal(out, &msg); err != nil || len(msg) != 1 || strings.Contains(msg["systemMessage"], "\n") {
		p.t.Fatalf("%v: the agent reads %q", err, out)
	}
	return msg["systemMessage"]
}

func TestAlert(t *testing.T) {
	t.Parallel()
	p := newPlace(t, map[string]string{"README.md": "hi", "tracked.txt": "t", ".gitignore": ".env\n/dist/\nnotes/\n"})
	p.git("add", ".")
	p.git("commit", "-q", "-m", "all")
	for f, s := range map[string]string{".env": "K=" + secretValue, "notes/plan.md": "plan", "notes/b.md": "b", "notes/c.md": "c", "notes/odd\nname": "o", "dist/app.js": "js", "run.log": "log", "node_modules/x/i.js": "dep"} {
		p.write(f, s)
	}
	p.init()
	turn := func(name string, do func()) string {
		t.Helper()
		p.k.prompt(name)
		p.k.full("toolu_"+name, do)
		return p.stopAsInstalled()
	}
	none := func(what, got string) {
		t.Helper()
		if got != "" {
			t.Errorf("%s: %s", what, got)
		}
	}

	// On without asking: init says so, status too, and the first turn already has it.
	if out := p.m.ok(p.ws, "status"); !strings.Contains(out, "alerts      on") || !strings.Contains(out, "--no-alert") {
		t.Errorf("status:\n%s", out)
	}
	if got := turn("a", func() { p.rm("notes/b.md") }); !strings.Contains(got, "1 file that is not in Git disappeared during this turn: notes/b.md.") {
		t.Errorf("on by default: %q", got)
	}
	// Off, and on again: what went missing meanwhile is not reported later.
	if out := p.m.ok(p.ws, "hooks", "install", "--no-alert"); !strings.Contains(out, "alerts are off") {
		t.Errorf("install says %s", out)
	}
	if out := p.m.ok(p.ws, "status"); !strings.Contains(out, "alerts      off") {
		t.Errorf("status:\n%s", out)
	}
	p.write("notes/e.md", "e")
	none("turned off", turn("a2", func() { p.rm("notes/e.md") }))
	if out := p.m.ok(p.ws, "hooks", "install", "--alert"); !strings.Contains(out, "alerts are on") {
		t.Errorf("install says %s", out)
	}
	none("deleted before it was on again", turn("b", func() {}))

	got := turn("c", func() {
		p.rm(".env")
		p.rm("tracked.txt")
		p.rm("dist/app.js")
		p.rm("run.log")
		p.rm("node_modules/x/i.js")
	})
	if !strings.Contains(got, "1 file that is not in Git disappeared during this turn: .env.") || strings.Contains(got, secretValue) {
		t.Errorf("the alert: %q", got)
	}
	// The command in it works.
	_, cmd, _ := strings.Cut(got, "Bring one back: tupley ")
	out := p.m.ok(p.ws, append(strings.Fields(cmd), "--apply")...)
	if read(t, p.path(".env")) != "K="+secretValue {
		t.Errorf("%q did not bring it back: %q\n%s", cmd, read(t, p.path(".env")), out)
	}
	_, cmd, _ = strings.Cut(got, "All changes: tupley ")
	cmd, _, _ = strings.Cut(cmd, ". ")
	if out := p.m.ok(p.ws, strings.Fields(cmd)...); !strings.Contains(out, "tracked.txt") {
		t.Errorf("%q says\n%s", cmd, out)
	}

	none("already back", turn("d", func() { p.rm(".env"); p.write(".env", "K=new") }))
	none("moved", turn("e", func() { p.mv("notes/c.md", "notes/d.md") }))
	none("made and deleted in the same turn", turn("f", func() { p.write("scratch", "x"); p.k.hook("toolu_f"); p.rm("scratch") }))
	// By hand between two turns: not in a turn.
	p.rm("notes/d.md")
	none("before the prompt", turn("g", func() {}))

	got = turn("h", func() { p.rm(".env"); p.rm("notes/plan.md"); p.rm("notes/odd\nname") })
	if !strings.Contains(got, `3 files that are not in Git disappeared during this turn: .env, "notes/odd\nname", notes/plan.md.`) {
		t.Errorf("three files: %q", got)
	}
	none("once only", p.stopAsInstalled())
	none("nor in the next turn", turn("i", func() {}))

	p.write("later", "x")
	p.m.ok(p.ws, "hooks", "install", "--no-alert")
	none("off again", turn("j", func() { p.rm("later") }))

	// Without Git nothing else has the file.
	q := newPlace(t, map[string]string{"README.md": "hi", "a.txt": "a"}).init()
	q.rm(".git")
	q.k.prompt("x")
	q.k.full("toolu_x", func() { q.rm("a.txt") })
	if got := q.stopAsInstalled(); !strings.Contains(got, "a.txt") {
		t.Errorf("without Git: %q", got)
	}
	q.m.fails("no way to show an alert", q.ws, "hooks", "install", "--agent", "opencode", "--alert")
}

// A workspace that v0.3.0 or v0.3.1 set up has no word about alerts in its config, or
// "alerts": true. Both are on now. Only false is off, and v0.3.1 reads that as off too.
func TestAlertDefaultForOlderConfig(t *testing.T) {
	t.Parallel()
	p := newPlace(t, map[string]string{"README.md": "hi", "a.txt": "a", "b.txt": "b"})
	out := p.m.ok(p.ws, "init")
	if !strings.Contains(out, "when a turn ends, the agent shows a line") || !strings.Contains(out, "--no-alert") {
		t.Errorf("init does not say that alerts are on:\n%s", out)
	}
	cfg := read(t, p.path(".tupley/config.json"))
	if strings.Contains(cfg, "alerts") {
		t.Errorf("a new config names alerts:\n%s", cfg)
	}
	turn := func(name string, do func()) string {
		t.Helper()
		p.k.prompt(name)
		p.k.full("toolu_"+name, do)
		return p.stopAsInstalled()
	}
	if got := turn("a", func() { p.rm("a.txt") }); !strings.Contains(got, "a.txt") {
		t.Errorf("no word in the config: %q", got)
	}
	p.m.ok(p.ws, "hooks", "install", "--no-alert")
	if cfg := read(t, p.path(".tupley/config.json")); !strings.Contains(cfg, `"alerts": false`) {
		t.Errorf("off is not in the config:\n%s", cfg)
	}
	if got := turn("b", func() { p.rm("b.txt") }); got != "" {
		t.Errorf("off: %q", got)
	}
}
