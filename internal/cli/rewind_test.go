package cli_test

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupleyai/tupley-cli/internal/meta"
)

// noAgentEnv keeps the agents' own variables from moving their directories.
var noAgentEnv = []string{"CLAUDE_CONFIG_DIR=", "CLAUDE_PROJECT_DIR=", "CODEX_HOME="}

// talk is an agent that writes its transcript in the order the real ones do: the
// call, then the hook, then the result.
type talk struct {
	t      *testing.T
	m      *machine
	agent  string
	ws, id string
	file   string
	n      int
}

func newTalk(t *testing.T, m *machine, agent, ws, id string) *talk {
	k := &talk{t: t, m: m, agent: agent, ws: ws, id: id}
	if agent == "codex" {
		k.file = filepath.Join(m.home, ".codex/sessions/2026/12/27/rollout-2026-12-27T10-00-00-"+id+".jsonl")
		k.add(obj{"type": "session_meta", "payload": obj{"id": id, "cwd": ws}})
	} else {
		k.file = filepath.Join(m.home, ".claude/projects", claudeProject(ws), id+".jsonl")
	}
	k.say("user", "please")
	return k
}

func (k *talk) add(rec obj) {
	k.t.Helper()
	b := k.text() + jsonl(k.t, rec)
	write(k.t, k.file, b, 0o600)
}

func (k *talk) text() string {
	b, _ := os.ReadFile(k.file)
	return string(b)
}

func (k *talk) say(role, text string) {
	if k.agent == "codex" {
		k.add(obj{"type": "response_item", "payload": obj{"type": "message", "role": role, "content": text}})
		return
	}
	k.n++
	k.add(obj{"type": role, "cwd": k.ws, "sessionId": k.id, "message": obj{"id": fmt.Sprint(k.id, "m", k.n), "role": role, "content": []any{obj{"type": "text", "text": text}}}})
}

func (k *talk) begin(call string) {
	k.n++
	if k.agent == "codex" { // code mode: the hook knows only the inner ID
		k.add(obj{"type": "response_item", "payload": obj{"type": "reasoning"}})
		k.add(obj{"type": "response_item", "payload": obj{"type": "custom_tool_call", "name": "exec", "call_id": "call_" + call}})
		k.add(obj{"type": "event_msg", "payload": obj{"type": "item_completed", "item": obj{"type": "CommandExecution", "id": "exec-" + call}}})
		return
	}
	id := fmt.Sprint(k.id, "m", k.n)
	k.add(obj{"type": "assistant", "cwd": k.ws, "message": obj{"id": id, "content": []any{obj{"type": "thinking", "thinking": "hm"}}}})
	k.add(obj{"type": "assistant", "cwd": k.ws, "message": obj{"id": id, "content": []any{obj{"type": "tool_use", "id": call, "name": "Bash"}}}})
}

func (k *talk) hook(call string) {
	k.t.Helper()
	id := call
	if k.agent == "codex" {
		id = "exec-" + call
	}
	k.send(fmt.Sprintf(`"hook_event_name":"PostToolUse","tool_name":"Bash","tool_use_id":"%s"`, id))
}

func (k *talk) send(fields string) {
	k.t.Helper()
	payload := fmt.Sprintf(`{"session_id":"%s","transcript_path":"%s","cwd":"%s",%s}`, k.id, inJSON(k.t, k.file), inJSON(k.t, k.ws), fields)
	n := *k.m
	n.env = append(slices.Clone(k.m.env), "TUPLEY_HOOK_AGENT="+k.agent)
	if r := n.exec(k.ws, payload, "save", "--hook"); r.code != 0 || r.out+r.err != "" {
		k.t.Fatalf("hook: %+v", r)
	}
}

func (k *talk) end(call string) {
	if k.agent == "codex" {
		k.add(obj{"type": "response_item", "payload": obj{"type": "custom_tool_call_output", "call_id": "call_" + call, "output": "ok"}})
		return
	}
	k.add(obj{"type": "user", "cwd": k.ws, "message": obj{"content": []any{obj{"type": "tool_result", "tool_use_id": call, "content": "ok"}}}})
}

// call is one tool call; the result is the transcript right after it.
func (k *talk) call(call string, do func()) string {
	k.t.Helper()
	k.begin(call)
	do()
	k.hook(call)
	k.end(call)
	return k.text()
}

func (k *talk) stop() string {
	k.say("assistant", "done")
	k.send(`"hook_event_name":"Stop","last_assistant_message":"done"`)
	return k.text()
}

// files is what matters of a workspace: names, types, modes and content.
func files(t *testing.T, ws string) map[string]string {
	out := map[string]string{}
	for p, v := range tree(t, ws, ".tupley") {
		full := filepath.Join(ws, p)
		st, err := os.Lstat(full)
		if err != nil {
			t.Fatal(p, err)
		}
		b, _ := os.ReadFile(full)
		if st.IsDir() {
			b = nil
		}
		out[p] = fmt.Sprint(st.Mode(), " ", string(b))
		_ = v
	}
	return out
}

func rewindSteps(t *testing.T, m *machine, ws string) []meta.Step {
	t.Helper()
	var log []meta.Step
	m.json(&log, ws, "log", "--limit", "0")
	slices.Reverse(log)
	return log
}

// Undo with nothing set up but the agent, for both agents: init without flags,
// tool calls, undo, undo again, redo.
func TestUndo(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex"} {
		t.Run(agent, func(t *testing.T) {
			m := newMachine(t, noAgentEnv...)
			ws := tempDir(t)
			w := func(name, data string) { t.Helper(); write(t, filepath.Join(ws, name), data, 0o644) }
			rm := func(name string) {
				t.Helper()
				if err := os.RemoveAll(filepath.Join(ws, name)); err != nil {
					t.Fatal(err)
				}
			}
			w("keep.txt", "keep")
			w("edit.txt", "one")
			w("gone/away.txt", "back please")
			w("run.sh", "#!/bin/sh")
			w(".tupleyignore", "*.local\n")
			os.Symlink("keep.txt", filepath.Join(ws, "link"))
			k := newTalk(t, m, agent, ws, agentID)

			out := m.ok(ws, "init")
			for _, want := range []string{"agent      " + agent, ".tupley/store", "store.key", "tupley undo"} {
				if !strings.Contains(out, want) {
					t.Errorf("init does not say %q:\n%s", want, out)
				}
			}
			key, err := os.Stat(filepath.Join(m.home, ".tupley/store.key"))
			if err != nil || !private(key) {
				t.Fatalf("key file: %v %v", key, err)
			}
			b, _ := os.ReadFile(filepath.Join(ws, ".tupley/config.json"))
			if strings.Contains(string(b), "passphrase") {
				t.Errorf("the workspace has the key too: %s", b)
			}
			files0, talk0 := files(t, ws), k.text()

			talk2 := k.call("toolu_a", func() { w("edit.txt", "two"); w("new/deep/a.txt", "a") })
			files2 := files(t, ws)
			// Never saved, so never to be touched. (Secret files are in
			// secrets_test.go: the local store saves them.)
			w("node_modules/x/index.js", "dep")
			w("new/deep/my.local", "mine")
			w("gone/my.local", "mine too")
			untouched := []string{"node_modules", "node_modules/x", "node_modules/x/index.js", "new/deep/my.local", "gone/my.local"}
			talk3 := k.call("toolu_b", func() { // one shell command, several files
				w("edit.txt", "three")
				rm("gone/away.txt")
				w("new/b.txt", "b")
				w("other/c.txt", "c")
				rm("link")
				w("link", "a file now")
				os.Chmod(filepath.Join(ws, "run.sh"), 0o755)
			})
			files3 := files(t, ws)
			without := func(m map[string]string) map[string]string {
				out := map[string]string{}
				for p, v := range m {
					if !slices.Contains(untouched, p) && p != "new" && p != "new/deep" { // the directories of my.local
						out[p] = v
					}
				}
				return out
			}
			check := func(what string, wantFiles map[string]string, wantTalk string) {
				t.Helper()
				got := files(t, ws)
				sameTree(t, what, without(got), without(wantFiles))
				for _, p := range untouched {
					if got[p] != files3[p] {
						t.Errorf("%s: %s was touched: %q", what, p, got[p])
					}
				}
				if k.text() != wantTalk {
					t.Errorf("%s: conversation is\n%s\nwant\n%s", what, k.text(), wantTalk)
				}
			}
			if got := len(rewindSteps(t, m, ws)); got != 3 {
				t.Fatalf("%d steps, want the baseline and two calls", got)
			}

			// A dry run, a "no" and no answer change nothing at all.
			before, history := tree(t, ws, ".tupley"), tree(t, filepath.Join(m.home, ".tupley/store"))
			out = m.ok(ws, "undo", "--dry-run")
			for _, want := range []string{"undo step 3 (Bash", "change back  edit.txt", "bring back   gone/away.txt", "delete       new/b.txt", "conversation goes back too"} {
				if !strings.Contains(out, want) {
					t.Errorf("dry run does not say %q:\n%s", want, out)
				}
			}
			m.fails("pass --yes", ws, "undo")
			if r := m.exec(ws, "n\n", "undo"); r.code != 1 || !strings.Contains(r.err, "nothing was changed") {
				t.Errorf("answer no: %+v", r)
			}
			if r := m.exec(ws, "y\n", "undo", "--json"); r.code != 1 || !strings.Contains(r.out, "--json needs") {
				t.Errorf("--json: %+v", r)
			}
			sameTree(t, "dry run", tree(t, ws, ".tupley"), before)
			sameTree(t, "store after a dry run", tree(t, filepath.Join(m.home, ".tupley/store")), history)
			check("dry run", files3, talk3)

			// Undo: the files and the conversation are as right after the first call.
			r := m.exec(ws, "y\n", "undo")
			if r.code != 0 {
				t.Fatalf("%+v", r)
			}
			changed := 6
			if runtime.GOOS == "windows" { // has no executable bit, so run.sh is the same
				changed = 5
			}
			for _, want := range []string{fmt.Sprintf("rewound to step 2: %d files changed, conversation at step 2", changed), "tupley rewind 4", "saved as step 5", agentID} {
				if !strings.Contains(r.out, want) {
					t.Errorf("undo does not say %q:\n%s", want, r.out)
				}
			}
			check("undo", files2, talk2)
			steps := rewindSteps(t, m, ws)
			if len(steps) != 5 || steps[3].Note != "before rewind" || steps[4].RewoundFrom != 2 || steps[4].AgentSessionID != agentID || steps[4].Agent != agent {
				t.Fatalf("steps after undo: %+v", steps)
			}
			if out := m.ok(ws, "log"); !strings.Contains(out, "rewound to step 2") || !strings.Contains(out, "before rewind") {
				t.Errorf("log:\n%s", out)
			}

			// Again: further back, to before the first call.
			m.ok(ws, "undo", "--yes")
			check("second undo", files0, talk0)
			m.fails("nothing to undo", ws, "undo", "--yes")
			check("nothing to undo", files0, talk0)

			// An undo can be undone.
			m.ok(ws, "rewind", "4", "--yes")
			check("redo", files3, talk3)

			// The agent goes on, and undo takes back what it did now.
			k.call("toolu_c", func() { w("edit.txt", "four") })
			k.stop()
			m.ok(ws, "undo", "--yes")
			check("undo after going on", files3, talk3)

			// --files-only
			m.ok(ws, "rewind", "2", "--yes", "--files-only")
			check("files only", files2, talk3)
			m.fails("steps 1 to", ws, "rewind", "99", "--yes")
			m.fails("not a step number", ws, "rewind", "x")
		})
	}
}

// Restore and fork give the same exact conversation.
func TestExactStep(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex"} {
		t.Run(agent, func(t *testing.T) {
			env := append([]string{pass}, noAgentEnv...)
			m, store, ws := newMachine(t, env...), tempDir(t), tempDir(t)
			k := newTalk(t, m, agent, ws, agentID)
			id := m.init(ws, "--dir", store)
			want := map[int]string{}
			for n := 2; n <= 4; n++ {
				want[n] = k.call(fmt.Sprint("toolu_", n), func() { write(t, filepath.Join(ws, "f"), fmt.Sprint(n), 0o644) })
			}
			killed := k.text()[:strings.LastIndex(strings.TrimSpace(k.text()), "\n")+1] // without the last result

			check := func(session string, n int, wantTalk, wantNote string) (*machine, string) {
				t.Helper()
				o := newMachine(t, env...)
				dir := ws // the same path, so that the transcript is comparable
				os.RemoveAll(ws)
				args := []string{"restore", session, "--dir", store, "--workspace", dir}
				if session == id {
					args = append(args, "--step", fmt.Sprint(n))
				}
				out := o.ok(o.home, args...)
				if (wantNote == "") == strings.Contains(out, "note:") || !strings.Contains(out, wantNote) {
					t.Errorf("step %d: want note %q:\n%s", n, wantNote, out)
				}
				if b, _ := os.ReadFile(filepath.Join(dir, "f")); string(b) != fmt.Sprint(n) {
					t.Errorf("step %d has f=%q", n, b)
				}
				b, _ := os.ReadFile(strings.Replace(k.file, m.home, o.home, 1))
				if string(b) != wantTalk {
					t.Errorf("step %d: conversation\n%s\nwant\n%s", n, b, wantTalk)
				}
				return o, dir
			}
			check(id, 2, want[2], "")
			check(id, 3, want[3], "")
			// Killed right after the last hook: the only allowed gap, and it is told.
			check(id, 4, killed, "ends one call before the files")

			var fork struct{ Session string }
			m.json(&fork, m.home, "fork", id, "--step", "3", "--dir", store)
			check(fork.Session, 3, want[3], "")
			// A fork of the fork still has it.
			m.json(&fork, m.home, "fork", fork.Session, "--dir", store)
			check(fork.Session, 3, want[3], "")
		})
	}
}

// Steps written by v0.1 have no call IDs.
func TestUndoOfOldSteps(t *testing.T) {
	old := os.Getenv("TUPLEY_TEST_OLD_BINARY")
	if old == "" {
		t.Skip("set TUPLEY_TEST_OLD_BINARY to a tupley v0.1 binary")
	}
	for _, agent := range []string{"claude-code", "codex"} {
		t.Run(agent, func(t *testing.T) {
			m := newMachine(t, append([]string{pass}, noAgentEnv...)...)
			ws, store := tempDir(t), tempDir(t)
			k := newTalk(t, m, agent, ws, agentID)
			current := binary
			binary = old
			defer func() { binary = current }()
			write(t, filepath.Join(ws, "f"), "0", 0o644)
			m.ok(ws, "init", "--dir", store)
			k.call("toolu_1", func() { write(t, filepath.Join(ws, "f"), "1", 0o644) })
			want := k.call("toolu_2", func() { write(t, filepath.Join(ws, "f"), "2", 0o644) })
			k.call("toolu_3", func() { write(t, filepath.Join(ws, "f"), "3", 0o644) })
			binary = current
			m.ok(ws, "undo", "--yes")
			if b, _ := os.ReadFile(filepath.Join(ws, "f")); string(b) != "2" || k.text() != want {
				t.Errorf("f=%s, conversation\n%s\nwant\n%s", b, k.text(), want)
			}
			binary = old // and the old version can go on with the session
			m.ok(ws, "log")
			m.ok(ws, "save")
			m.ok(ws, "restore", k.sessionID(), "--dir", store, "--workspace", tempDir(t))
		})
	}
}

func (k *talk) sessionID() string {
	var st struct{ Session string }
	k.m.json(&st, k.ws, "status")
	return st.Session
}

// Both agents in one workspace: each step has the conversation of the agent that
// made it.
func TestTwoAgents(t *testing.T) {
	m := newMachine(t, noAgentEnv...)
	ws := tempDir(t)
	a := newTalk(t, m, "claude-code", ws, agentID)
	b := newTalk(t, m, "codex", ws, "22222222-19fa-41d2-8238-13269b9b3ca0")
	f := filepath.Join(ws, "f")
	out := m.ok(ws, "init")
	for _, h := range []string{".claude/settings.local.json", ".codex/hooks.json"} {
		if !strings.Contains(out, filepath.FromSlash(h)) {
			t.Errorf("init did not install %s:\n%s", h, out)
		}
	}
	a.call("toolu_1", func() { write(t, f, "1", 0o644) })
	first := b.call("b1", func() { write(t, f, "2", 0o644) })
	b.call("b2", func() { write(t, f, "3", 0o644) })
	last := a.call("toolu_2", func() { write(t, f, "4", 0o644) })
	out = m.ok(ws, "rewind", "3", "--yes")
	if got, _ := os.ReadFile(f); string(got) != "2" || b.text() != first || a.text() != last {
		t.Errorf("f=%s\ncodex:\n%s\nclaude:\n%s", got, b.text(), a.text())
	}
	if !strings.Contains(out, "codex resume") || !strings.Contains(out, "1 other conversation(s)") {
		t.Errorf("rewind says:\n%s", out)
	}
}

// Undo must not lose what no step has.
func TestRewindProtects(t *testing.T) {
	m := newMachine(t, append([]string{"TUPLEY_SECRETS=skip"}, noAgentEnv...)...)
	ws := tempDir(t)
	p := func(n string) string { return filepath.Join(ws, n) }
	write(t, p("config"), "a file", 0o644)
	write(t, p("notes"), "1", 0o644)
	m.init(ws)
	m.save(ws)
	// "config" becomes a directory with a secret; "notes" becomes ignored.
	os.Remove(p("config"))
	write(t, p("config/.env"), "KEY=1", 0o600)
	write(t, p("notes"), "2", 0o644)
	write(t, p(".tupleyignore"), "notes\n", 0o644)
	m.save(ws)
	m.fails("in the way of a file", ws, "rewind", "1", "--yes")
	if b, _ := os.ReadFile(p("config/.env")); string(b) != "KEY=1" {
		t.Fatalf("the secret is %q", b)
	}
	os.Rename(p("config/.env"), p("moved.pem"))
	out := m.ok(ws, "rewind", "1", "--yes")
	if b, _ := os.ReadFile(p("notes")); string(b) != "2" || !strings.Contains(out, "left alone") {
		t.Errorf("an ignored file was overwritten: %q\n%s", b, out)
	}
	if b, _ := os.ReadFile(p("config")); string(b) != "a file" {
		t.Errorf("config is %q", b)
	}
	if b, _ := os.ReadFile(p("moved.pem")); string(b) != "KEY=1" {
		t.Errorf("the secret is %q", b)
	}

	if runtime.GOOS == "windows" {
		return // no permission bits, so the next part cannot make a file unreadable
	}
	// If the state before cannot be saved, nothing changes.
	write(t, p("notes2"), "x", 0o644)
	m.save(ws)
	write(t, p("locked"), "x", 0o000)
	before := tree(t, ws, ".tupley", "locked")
	m.fails("nothing was changed", ws, "rewind", "1", "--yes")
	sameTree(t, "failed save", tree(t, ws, ".tupley", "locked"), before)
	os.Remove(p("locked"))
}

// Git history made by the agent goes back as well, and lockfiles are noticed.
func TestRewindGit(t *testing.T) {
	m := newMachine(t, noAgentEnv...)
	ws := tempDir(t)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	git("init", "-q", "-b", "main")
	write(t, filepath.Join(ws, "a"), "1", 0o644)
	write(t, filepath.Join(ws, "package-lock.json"), "{}", 0o644)
	git("add", "a", "package-lock.json")
	git("commit", "-qm", "one")
	head := git("rev-parse", "HEAD")
	k := newTalk(t, m, "claude-code", ws, agentID)
	m.ok(ws, "init")
	status := git("status", "--porcelain")
	k.call("toolu_1", func() {
		write(t, filepath.Join(ws, "a"), "2", 0o644)
		write(t, filepath.Join(ws, "package-lock.json"), `{"x":1}`, 0o644)
		git("checkout", "-qb", "topic")
		git("commit", "-qam", "two")
	})
	out := m.ok(ws, "undo", "--yes")
	if git("rev-parse", "HEAD") != head || git("branch", "--show-current") != "main" || git("status", "--porcelain") != status {
		t.Errorf("git: %s on %s, status %q", git("rev-parse", "HEAD"), git("branch", "--show-current"), git("status", "--porcelain"))
	}
	git("fsck", "--strict")
	if !strings.Contains(out, "install dependencies with: npm ci") {
		t.Errorf("undo says:\n%s", out)
	}
}

func TestRewindWhileAgentRuns(t *testing.T) {
	m := newMachine(t, noAgentEnv...)
	ws := tempDir(t)
	k := newTalk(t, m, "claude-code", ws, agentID)
	m.ok(ws, "init")
	k.call("toolu_1", func() { write(t, filepath.Join(ws, "f"), "1", 0o644) })
	// Any program called claude will do. This one waits for its input.
	claude := filepath.Join(tempDir(t), "claude"+filepath.Ext(binary)) // .exe on Windows
	b, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claude, b, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(claude, "save", "--hook")
	dir := ws
	if runtime.GOOS == "windows" {
		dir = strings.ToUpper(ws) // the same directory there
	}
	cmd.Dir, cmd.Env = dir, append(os.Environ(), homeEnv(tempDir(t))...)
	in, _ := cmd.StdinPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { in.Close(); cmd.Wait() }()
	_, _ = io.WriteString(in, " ")
	time.Sleep(200 * time.Millisecond)
	before := tree(t, ws, ".tupley")
	m.fails("claude (process ", ws, "undo", "--yes")
	if r := m.exec(ws, "y\n", "undo"); r.code != 1 || !strings.Contains(r.err, "Quit it") {
		t.Errorf("%+v", r)
	}
	if out := m.ok(ws, "undo", "--dry-run"); !strings.Contains(out, "still running") {
		t.Errorf("dry run:\n%s", out)
	}
	sameTree(t, "refused undo", tree(t, ws, ".tupley"), before)
	m.ok(ws, "undo", "--yes", "--files-only")
	if _, err := os.Stat(filepath.Join(ws, "f")); err == nil {
		t.Error("--files-only did not undo")
	}
}

// Custom state paths go back too.
func TestRewindStatePaths(t *testing.T) {
	m := newMachine(t, noAgentEnv...)
	ws, dir := tempDir(t), tempDir(t)
	file := filepath.Join(tempDir(t), "db")
	write(t, filepath.Join(dir, "a"), "1", 0o644)
	write(t, file, "1", 0o644)
	m.ok(ws, "init", "--state-path", "d="+dir, "--state-path", "f="+file)
	m.save(ws)
	write(t, filepath.Join(dir, "a"), "2", 0o644)
	write(t, filepath.Join(dir, "b"), "2", 0o644)
	write(t, file, "2", 0o644)
	m.ok(ws, "rewind", "1", "--yes")
	a, _ := os.ReadFile(filepath.Join(dir, "a"))
	f, _ := os.ReadFile(file)
	if _, err := os.Stat(filepath.Join(dir, "b")); err == nil || string(a)+string(f) != "11" {
		t.Errorf("a=%s f=%s b: %v", a, f, err)
	}
}

// Names that differ only in case are the same file on most Macs.
func TestRewindCaseRename(t *testing.T) {
	m := newMachine(t, noAgentEnv...)
	ws := tempDir(t)
	write(t, filepath.Join(ws, "File.txt"), "1", 0o644)
	write(t, filepath.Join(ws, "Dir/x"), "1", 0o644)
	want := files(t, ws)
	m.ok(ws, "init")
	m.save(ws)
	for _, r := range [][2]string{{"File.txt", "file.txt"}, {"Dir", "dir"}} {
		if err := os.Rename(filepath.Join(ws, r[0]), filepath.Join(ws, r[1])); err != nil {
			t.Fatal(err)
		}
	}
	m.save(ws)
	changed := files(t, ws)
	m.ok(ws, "rewind", "1", "--yes")
	sameTree(t, "rewind", files(t, ws), want)
	m.ok(ws, "rewind", "2", "--yes")
	sameTree(t, "redo", files(t, ws), changed)
}

func TestSubagentCall(t *testing.T) {
	m := newMachine(t, noAgentEnv...)
	ws := tempDir(t)
	k := newTalk(t, m, "claude-code", ws, agentID)
	f := filepath.Join(ws, "f")
	m.ok(ws, "init")
	k.begin("toolu_task")
	during := k.text()
	write(t, f, "1", 0o644)
	k.send(`"hook_event_name":"PostToolUse","tool_name":"Bash","tool_use_id":"toolu_sub","agent_id":"a1"`)
	write(t, f, "2", 0o644)
	k.hook("toolu_task")
	k.end("toolu_task")
	out := m.ok(ws, "undo", "--yes")
	if b, _ := os.ReadFile(f); string(b) != "1" || k.text() != during || !strings.Contains(out, "inside a subagent") {
		t.Errorf("f=%s\n%s\n%s", b, out, k.text())
	}
}

// In a linked worktree the history is kept in the main repository, so a commit made
// there stays after an undo. Undo names it, and --move-head takes HEAD back too.
func TestRewindLinkedWorktree(t *testing.T) {
	m := newMachine(t, noAgentEnv...)
	repo, ws := tempDir(t), filepath.Join(tempDir(t), "wt")
	gitIn := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	git := func(args ...string) string { t.Helper(); return gitIn(ws, args...) }
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	gitIn(repo, "init", "-q", "-b", "main")
	write(t, filepath.Join(repo, "a"), "1", 0o644)
	gitIn(repo, "add", "a")
	gitIn(repo, "commit", "-qm", "one")
	gitIn(repo, "worktree", "add", "-q", "-b", "topic", ws)
	one := git("rev-parse", "HEAD")

	k := newTalk(t, m, "claude-code", ws, agentID)
	m.ok(ws, "init")
	commitStep := func(call, data, msg string) {
		k.call(call, func() {
			write(t, filepath.Join(ws, "a"), data, 0o644)
			git("commit", "-qam", msg)
		})
	}
	commitStep("toolu_1", "2", "two")
	two := git("rev-parse", "HEAD")

	// Without the flag: the file goes back, the commit stays, and undo says so.
	if out := m.ok(ws, "undo", "--dry-run"); !strings.Contains(out, "git: HEAD stays at "+two[:7]+` "two"`) {
		t.Errorf("dry run says:\n%s", out)
	}
	out := m.ok(ws, "undo", "--yes")
	if read(filepath.Join(ws, "a")) != "1" || git("rev-parse", "HEAD") != two {
		t.Errorf("a = %q, HEAD = %s", read(filepath.Join(ws, "a")), git("rev-parse", "HEAD"))
	}
	for _, want := range []string{
		"git: 1 commit made after step 1 is still there; HEAD is at " + two[:7] + ` "two"`,
		"To move HEAD too: git reset " + one[:7],
	} {
		if !strings.Contains(out, want) {
			t.Errorf("undo does not say %q:\n%s", want, out)
		}
	}
	var res struct {
		Git struct {
			Head, StepHead string
			Ahead          int
			Linked, Moved  bool
		}
	}

	// With the flag: HEAD and the index go back, the files are the restored ones,
	// and the commit is still reachable from the reflog.
	git("reset", "-q", "--hard", two)
	m.save(ws)
	commitStep("toolu_2", "3", "three")
	three := git("rev-parse", "HEAD")
	m.json(&res, ws, "undo", "--yes", "--move-head")
	if !res.Git.Moved || res.Git.Head != two || git("rev-parse", "HEAD") != two || git("branch", "--show-current") != "topic" {
		t.Errorf("--move-head: %+v, HEAD = %s on %s", res.Git, git("rev-parse", "HEAD"), git("branch", "--show-current"))
	}
	// The hook file that init wrote may be untracked; tracked files must be clean.
	if status := git("status", "--porcelain", "--untracked-files=no"); read(filepath.Join(ws, "a")) != "2" || status != "" {
		t.Errorf("a = %q, status %q", read(filepath.Join(ws, "a")), status)
	}
	if !strings.Contains(git("reflog", "-3", "--format=%H"), three) {
		t.Errorf("the commit that was left is not in the reflog:\n%s", git("reflog", "-3"))
	}
	gitIn(repo, "fsck", "--strict")

	// On another branch than the step was saved on, HEAD is left alone.
	commitStep("toolu_3", "4", "four")
	git("checkout", "-q", "-b", "other")
	out = m.ok(ws, "undo", "--yes", "--move-head")
	if !strings.Contains(out, "HEAD was left alone: the step was saved on branch topic and this is branch other") {
		t.Errorf("on another branch undo says:\n%s", out)
	}
}

// HEAD does not leave a commit that is on a remote branch without a yes to just that.
func TestMoveHeadPushed(t *testing.T) {
	t.Parallel()
	m := newMachine(t, noAgentEnv...)
	origin, repo, ws := tempDir(t), tempDir(t), filepath.Join(tempDir(t), "wt")
	gitIn := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	git := func(args ...string) string { t.Helper(); return gitIn(ws, args...) }
	gitIn(origin, "init", "-q", "--bare")
	gitIn(repo, "init", "-q", "-b", "main")
	write(t, filepath.Join(repo, "a"), "1", 0o644)
	gitIn(repo, "add", "a")
	gitIn(repo, "commit", "-qm", "one")
	gitIn(repo, "remote", "add", "origin", origin)
	gitIn(repo, "worktree", "add", "-q", "-b", "topic", ws)
	git("push", "-q", "origin", "topic")
	one := git("rev-parse", "HEAD")
	k := newTalk(t, m, "claude-code", ws, agentID)
	m.ok(ws, "init")
	k.call("toolu_1", func() {
		write(t, filepath.Join(ws, "a"), "2", 0o644)
		git("commit", "-qam", "two")
		git("push", "-q", "origin", "topic")
		write(t, filepath.Join(ws, "a"), "3", 0o644)
		git("commit", "-qam", "three") // not pushed
	})
	three, two := git("rev-parse", "HEAD"), git("rev-parse", "HEAD~1")
	is := func(what, a, head string) {
		t.Helper()
		if b, _ := os.ReadFile(filepath.Join(ws, "a")); string(b) != a || git("rev-parse", "HEAD") != head {
			t.Errorf("%s: a = %q, HEAD = %s", what, b, git("rev-parse", "HEAD"))
		}
	}
	again := func() {
		t.Helper()
		git("reset", "-q", "--hard", three)
		m.ok(ws, "rewind", "2", "--yes", "--files-only")
	}
	onOrigin := two[:7] + ` "two" is already on origin/topic`
	revert := "git revert --no-edit " + one[:7] + ".." + three[:7]
	undo := []string{"rewind", "1", "--move-head"}

	if out := m.ok(ws, append(undo, "--dry-run")...); !strings.Contains(out, onOrigin) || !strings.Contains(out, revert) {
		t.Errorf("dry run:\n%s", out)
	}
	is("dry run", "3", three)

	// --yes is no answer to a question that nobody saw.
	out := m.ok(ws, append(undo, "--yes")...)
	is("--yes", "1", three)
	for _, want := range []string{"HEAD was left alone", onOrigin, "git revert", "git reset " + one[:7]} {
		if !strings.Contains(out, want) {
			t.Errorf("--yes does not say %q:\n%s", want, out)
		}
	}
	// What it says there is true: committing the files takes the commits back.
	git("commit", "-qam", "back")
	if d := git("diff", one, "HEAD", "--", "a"); d != "" {
		t.Errorf("after the commit:\n%s", d)
	}

	for _, c := range []struct{ name, in, a, head string }{
		{"no to all", "n\n", "3", three},
		{"no to HEAD", "y\nn\n", "1", three},
		{"yes to both", "y\ny\n", "1", one},
	} {
		again()
		if r := m.exec(ws, c.in, undo...); (r.code == 0) != (c.in != "n\n") {
			t.Errorf("%s: exit %d\n%s%s", c.name, r.code, r.out, r.err)
		}
		is(c.name, c.a, c.head)
	}
	again()
	if r := m.exec(ws, "y\n", undo...); r.code == 0 {
		t.Errorf("no answer to the second question:\n%s", r.out)
	}
	is("no answer", "3", three)

	// The revert that the plan names works.
	git("revert", "--no-edit", one+".."+three)
	is("revert", "1", git("rev-parse", "HEAD"))
}

// Where .git is a directory it is part of the step, so nothing is said about HEAD.
func TestRewindGitSaysNothing(t *testing.T) {
	m := newMachine(t, noAgentEnv...)
	ws := tempDir(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
	}
	git("init", "-q", "-b", "main")
	write(t, filepath.Join(ws, "a"), "1", 0o644)
	git("add", "a")
	git("commit", "-qm", "one")
	k := newTalk(t, m, "claude-code", ws, agentID)
	m.ok(ws, "init")
	k.call("toolu_1", func() {
		write(t, filepath.Join(ws, "a"), "2", 0o644)
		git("commit", "-qam", "two")
	})
	if out := m.ok(ws, "undo", "--yes", "--move-head"); strings.Contains(out, "git:") {
		t.Errorf("undo says:\n%s", out)
	}
}
