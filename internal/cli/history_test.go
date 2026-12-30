package cli_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tupleyai/tupley-cli/internal/app"
)

func (p *place) history(file string) (h app.History) {
	p.t.Helper()
	p.m.json(&h, p.ws, "history", "--path", file)
	return h
}

// trail is the history of a file in short: kind, from and to of each change.
func trail(h app.History) string {
	out := []string{}
	for _, e := range h.Events {
		out = append(out, fmt.Sprintf("%s %d-%d", e.Kind, e.From, e.To))
	}
	return strings.Join(out, ", ")
}

func paths(changes []app.FileChange) string {
	out := []string{}
	for _, c := range changes {
		out = append(out, c.Kind+" "+c.Path)
	}
	return strings.Join(out, ", ")
}

func TestHistory(t *testing.T) {
	t.Parallel()
	p := newPlace(t, map[string]string{"README.md": "hi", "app.toml": secretValue, "sub/app.toml": "x", "node_modules/x/i.js": "dep", "notes.txt": "n"}).init()
	p.k.call("toolu_a", func() { p.write("app.toml", secretValue+"2") })                                  // 2
	p.k.call("toolu_b", func() { p.write("other.txt", "x") })                                             // 3
	p.k.call("toolu_c", func() { p.rm("app.toml"); p.write("fix.sh", "echo "+secretValue) })              // 4
	p.write("app.toml", "by hand")                                                                        // an edit between two steps
	p.k.call("toolu_d", func() { p.write("other.txt", "y") })                                             // 5
	p.k.call("toolu_e", func() { p.write(".tupleyignore", "notes.txt\n*.log\n"); p.write("a.log", "l") }) // 6
	p.k.call("toolu_f", func() { p.rm("app.toml"); p.git("commit", "-q", "--allow-empty", "-m", "x") })   // 7
	before, store := p.all(), p.store()

	h := p.history("app.toml")
	if want := "added 0-1, modified 1-2, deleted 3-4, added 4-5, deleted 6-7"; trail(h) != want || h.State != app.FileDeleted || h.LastStep != 6 || h.OnDisk || h.Incomplete {
		t.Errorf("app.toml: %s, %+v\nwant %s", trail(h), h, want)
	}
	if e := h.Events[2]; paths(e.Others) != "added fix.sh" || e.ToolName != "Bash" || e.Trigger != "tool" {
		t.Errorf("the first deletion: %+v", e)
	}
	if e := h.Events[4]; len(e.Others) != 0 || e.GitFiles == 0 {
		t.Errorf("the second deletion: %+v", e)
	}
	out := p.m.ok(p.ws, "history", "--path", "./app.toml")
	for _, want := range []string{"app.toml: deleted between step 6 and step 7; it is not in the workspace now", "tupley recover app.toml --from 6", "deleted   between step 3 and step 4 (tool: Bash", "A fix.sh", "of git itself"} {
		if !strings.Contains(out, want) {
			t.Errorf("history does not say %q:\n%s", want, out)
		}
	}
	if out += p.m.ok(p.ws, "history", "--path", "app.toml", "--json"); strings.Contains(out, "do-not-print") {
		t.Errorf("the content is in the output:\n%s", out)
	}

	for file, want := range map[string]string{
		"README.md":           "saved 7: added 0-1",
		"notes.txt":           "excluded 5: added 0-1, excluded 5-6",
		"a.log":               "excluded 0: ",
		"node_modules/x/i.js": "excluded 0: ",
		"nothing.txt":         "never-saved 0: ",
		"sub":                 "never-saved 0: ",
	} {
		h := p.history(file)
		if got := fmt.Sprintf("%s %d: %s", h.State, h.LastStep, trail(h)); got != want {
			t.Errorf("%s: %s, want %s", file, got, want)
		}
	}
	if h := p.history("deep/app.toml"); strings.Join(h.Similar, " ") != "app.toml sub/app.toml" {
		t.Errorf("similar: %v", h.Similar)
	}
	p.m.fails("absolute path", p.ws, "history", "--path", "/etc/hosts")
	p.m.fails("Use --path", p.ws, "history")
	sameTree(t, "after reading", p.all(), before)
	sameTree(t, "store after reading", p.store(), store)

	// A step that is gone: what the others say stays, and it says what is missing.
	p.each(filepath.Join(p.m.home, ".tupley/store"), "steps/000004.json", os.Remove)
	os.RemoveAll(filepath.Join(p.m.home, ".tupley/cache"))
	h = p.history("app.toml")
	if want := "added 0-1, modified 1-2, modified 3-5, deleted 6-7"; trail(h) != want || !h.Incomplete || len(h.Unreadable) != 1 || h.Unreadable[0].Step != 4 {
		t.Errorf("without step 4: %s, %+v\nwant %s", trail(h), h, want)
	}
	if h := p.history("nothing.txt"); h.State != app.FileUnknown {
		t.Errorf("a file that step 4 may have had: %+v", h)
	}
	if out := p.m.ok(p.ws, "history", "--path", "app.toml"); !strings.Contains(out, "INCOMPLETE: 1 step cannot be read") {
		t.Errorf("history does not say what is missing:\n%s", out)
	}
}
