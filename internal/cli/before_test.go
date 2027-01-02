package cli_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/tupleyai/tupley-cli/internal/meta"
)

// before is the hook that runs before a call.
func (k *talk) before(call string) {
	k.t.Helper()
	if k.agent == "codex" {
		call = "exec-" + call
	}
	k.send(fmt.Sprintf(`"hook_event_name":"PreToolUse","tool_name":"Bash","tool_use_id":"%s"`, call))
}

func (k *talk) prompt(text string) {
	k.t.Helper()
	k.send(fmt.Sprintf(`"hook_event_name":"UserPromptSubmit","prompt":%q`, text))
	k.say("user", text)
}

// full is a tool call with both hooks.
func (k *talk) full(call string, do func()) string {
	k.t.Helper()
	k.begin(call)
	k.before(call)
	do()
	k.hook(call)
	k.end(call)
	return k.text()
}

func notes(steps []meta.Step) string {
	out := []string{}
	for _, s := range steps {
		n := s.Note
		if n == "" {
			n = s.Trigger
		}
		out = append(out, n)
	}
	return strings.Join(out, ", ")
}

// An edit by hand, and then an agent that throws it away. Without a save before the
// call no step ever had the edit.
func TestUndoKeepsEditsByHand(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{"claude-code", "codex"} {
		t.Run(agent, func(t *testing.T) {
			t.Parallel()
			p := newPlace(t, map[string]string{"README.md": "hi", "app.txt": "committed", "other.txt": "o"})
			p.git("add", ".")
			p.git("commit", "-q", "-m", "all")
			p.k = newTalk(t, p.m, agent, p.ws, agentID)
			p.init()
			talk2 := p.k.full("toolu_a", func() { p.write("made.txt", "by the agent") }) // 2
			p.write("app.txt", "edited by hand")
			p.k.full("toolu_b", func() { p.git("checkout", "--", ".") }) // 3 before it, 4 after it
			if got := read(t, p.path("app.txt")); got != "committed" {
				t.Fatalf("checkout left %q", got)
			}
			steps := rewindSteps(t, p.m, p.ws)
			if got := notes(steps); got != "before the first call, tool, before a call, tool" {
				t.Fatalf("steps: %s", got)
			}
			if s := steps[2]; s.Trigger != "manual" || s.ToolName != "Bash" || strings.Join(s.ChangedFiles, " ") != "app.txt" || len(s.ToolCallIDs) != 0 || s.AgentSessionID != agentID {
				t.Errorf("the step before: %+v", s)
			}
			if steps[1].CallFrom != 1 || steps[3].CallFrom != 3 {
				t.Errorf("calls began at %d and %d", steps[1].CallFrom, steps[3].CallFrom)
			}
			log := strings.Split(p.m.ok(p.ws, "log"), "\n")
			if f := strings.Fields(log[2]); f[0] != "3" || !slices.Contains(f, "before") || !strings.Contains(log[2], "before a call") || strings.Contains(log[1], "before") {
				t.Errorf("log:\n%s", strings.Join(log, "\n"))
			}
			if out := p.m.ok(p.ws, "history", "--path", "app.txt"); !strings.Contains(out, "between step 2 and step 3 (saved before a call of Bash") {
				t.Errorf("history:\n%s", out)
			}

			p.m.ok(p.ws, "undo", "--yes")
			if got := read(t, p.path("app.txt")) + ", " + read(t, p.path("made.txt")); got != "edited by hand, by the agent" {
				t.Errorf("after undo: %s", got)
			}
			if p.k.text() != talk2 {
				t.Errorf("conversation after undo:\n%s\nwant\n%s", p.k.text(), talk2)
			}
			// The next one takes back the call before that. The edit is newer, so it
			// goes too, and the plan says so.
			if out := p.m.ok(p.ws, "undo", "--dry-run"); !strings.Contains(out, "undo step 2") || !strings.Contains(out, "maybe by you") || !strings.Contains(out, "app.txt") {
				t.Errorf("the second undo:\n%s", out)
			}
			p.m.ok(p.ws, "undo", "--yes")
			if got := read(t, p.path("app.txt")); got != "committed" {
				t.Errorf("after the second undo: %s", got)
			}
			p.m.ok(p.ws, "rewind", "3", "--yes")
			if got := read(t, p.path("app.txt")); got != "edited by hand" || p.k.text() != talk2 {
				t.Errorf("rewind to the step before a call: %s, conversation\n%s", got, p.k.text())
			}
		})
	}
}

// If nothing changed there is no step, and nothing is stored.
func TestNoStepBeforeWithoutChanges(t *testing.T) {
	t.Parallel()
	p := newPlace(t, map[string]string{"README.md": "hi", "app.txt": "a", "node_modules/x/i.js": "dep"}).init()
	p.k.full("toolu_a", func() { p.write("app.txt", "b") })
	p.k.stop()
	steps, store := rewindSteps(t, p.m, p.ws), p.store()
	p.write("node_modules/x/i.js", "never saved")
	os.Chtimes(p.path("README.md"), steps[0].CreatedAt, steps[0].CreatedAt) // touched, not changed
	p.k.prompt("go on")
	for i := range 3 {
		p.k.before(fmt.Sprint("toolu_", i))
	}
	sameTree(t, "store", p.store(), store)
	if got := rewindSteps(t, p.m, p.ws); len(got) != len(steps) {
		t.Errorf("steps: %s", notes(got))
	}

	// Before a prompt there is one if somebody edited a file.
	p.write("app.txt", "by hand")
	p.k.prompt("now this")
	p.k.full("toolu_b", func() { p.rm("app.txt") })
	if got := notes(rewindSteps(t, p.m, p.ws)); got != "before the first call, tool, stop, before a prompt, tool" {
		t.Errorf("steps: %s", got)
	}
	p.m.ok(p.ws, "undo", "--yes")
	if got := read(t, p.path("app.txt")); got != "by hand" {
		t.Errorf("after undo: %s", got)
	}
}

// Two calls at the same time: the hook before the second one sees what the first one
// did so far. That is not a state to go back to.
func TestUndoOfParallelCalls(t *testing.T) {
	t.Parallel()
	p := newPlace(t, map[string]string{"README.md": "hi", "a.txt": "a", "b.txt": "b"}).init()
	p.k.begin("toolu_a")
	p.k.begin("toolu_b")
	p.k.before("toolu_a")
	p.write("a.txt", "half")
	p.k.before("toolu_b") // 2
	p.write("a.txt", "all")
	p.k.hook("toolu_a") // 3
	p.k.end("toolu_a")
	p.write("b.txt", "all")
	p.k.hook("toolu_b") // 4
	p.k.end("toolu_b")
	steps := rewindSteps(t, p.m, p.ws)
	if got := notes(steps); got != "before the first call, before a call, tool, tool" || steps[2].CallFrom != 1 || steps[3].CallFrom != 2 {
		t.Fatalf("steps: %s, from %d and %d", got, steps[2].CallFrom, steps[3].CallFrom)
	}
	want := func(what, a, b string) {
		t.Helper()
		if got := read(t, p.path("a.txt")) + " " + read(t, p.path("b.txt")); got != a+" "+b {
			t.Errorf("%s: %s, want %s %s", what, got, a, b)
		}
	}
	p.m.ok(p.ws, "undo", "--yes")
	want("undo", "all", "b")
	p.m.ok(p.ws, "undo", "--yes")
	want("second undo", "a", "b")
}

// Whatever goes wrong before a call, the agent hears nothing of it and goes on.
func TestHookBeforeNeverFails(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(p *place){
		"no storage":         func(p *place) { os.RemoveAll(filepath.Join(p.m.home, ".tupley/store")) },
		"no key":             func(p *place) { os.Remove(filepath.Join(p.m.home, ".tupley/store.key")) },
		"broken settings":    func(p *place) { p.write(".tupley/config.json", "{") },
		"broken call list":   func(p *place) { p.write(".tupley/calls.json", "{") },
		"an unreadable file": func(p *place) { p.write("x", "x"); os.Chmod(p.path("x"), 0) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if name == "an unreadable file" && runtime.GOOS == "windows" {
				t.Skip("no permission bits on Windows, so the test cannot make a file unreadable")
			}
			p := newPlace(t, map[string]string{"README.md": "hi", "app.txt": "a"}).init()
			p.write("app.txt", "by hand")
			spoil(p)
			p.k.before("toolu_a") // checks the exit code and that there is no output
			p.k.prompt("and this")
			if got := read(t, p.path("app.txt")); got != "by hand" {
				t.Errorf("the file is %q", got)
			}
		})
	}
	if runtime.GOOS == "windows" {
		return // no shell reads the hook there; TestWindowsHooks has its form
	}
	// Without the program itself the shell says so, but not with exit code 2.
	p := newPlace(t, map[string]string{"README.md": "hi"}).init()
	b := read(t, p.path(".claude/settings.local.json"))
	if strings.Count(b, " save --hook >/dev/null || exit 1") != 5 {
		t.Errorf("hooks:\n%s", b)
	}
}
