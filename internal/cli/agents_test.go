package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/tupleyai/tupley-cli/internal/meta"
)

// The session files below are made up, but have the names, places and record
// shapes that the agents use; internal/agent/SOURCES.md says where that is from.
const agentID = "00893aaf-19fa-41d2-8238-13269b9b3ca0"

func claudeProject(ws string) string {
	return regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(ws, "-")
}

// inJSON is a string as it stands between the quotes in JSON.
func inJSON(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b[1 : len(b)-1])
}

// hookLines counts the hooks of Tupley in the settings of Claude Code. On Windows the
// flags are in a list of their own.
func hookLines(settings string) int {
	if runtime.GOOS == "windows" {
		return strings.Count(settings, `"--from"`)
	}
	return strings.Count(settings, "save --hook")
}

// private reports whether only the owner can read a file. Windows has no such bits:
// there the directory of the user decides, and the mode says nothing.
func private(st os.FileInfo) bool {
	return runtime.GOOS == "windows" || st.Mode().Perm() == 0o600
}

type agentCase struct {
	name string
	id   string
	// session writes the state after n turns; it names ws like the agent would.
	session func(t *testing.T, home, ws string, n int)
	// state lists where the agent on a machine looks, relative to home or, with
	// a leading "ws:", to the workspace.
	state    func(ws string) []string
	secrets  []string // relative to home, must never be saved
	foreign  func(ws string) []string
	hookFile string
	tool     string // hook payload; %C is the working directory
	stop     string
	resume   string
}

func jsonl(t *testing.T, recs ...any) string {
	t.Helper()
	var b strings.Builder
	for _, r := range recs {
		if err := json.NewEncoder(&b).Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	return b.String()
}

type obj = map[string]any

func agentCases() []agentCase {
	const rollout = ".codex/sessions/2026/12/27/rollout-2026-12-27T10-00-00-" + agentID + ".jsonl"
	turns := func(n int, rec func(i int) any) []any {
		var out []any
		for i := 1; i <= n; i++ {
			out = append(out, rec(i))
		}
		return out
	}
	return []agentCase{
		{
			name: "claude-code", id: agentID,
			session: func(t *testing.T, home, ws string, n int) {
				dir := filepath.Join(home, ".claude/projects", claudeProject(ws))
				recs := append([]any{obj{"type": "user", "sessionId": agentID, "cwd": ws, "message": obj{"role": "user", "content": "go"}}},
					turns(n, func(i int) any {
						return obj{"type": "assistant", "sessionId": agentID, "cwd": ws, "message": obj{"role": "assistant",
							"content": []any{obj{"type": "tool_use", "id": "toolu_1", "name": "Write"}, obj{"type": "text", "text": "done"}}}}
					})...)
				write(t, filepath.Join(dir, agentID+".jsonl"), jsonl(t, recs...), 0o600)
				write(t, filepath.Join(dir, agentID, "subagents/agent-a1.jsonl"), jsonl(t, obj{"type": "user", "cwd": ws}), 0o600)
				write(t, filepath.Join(home, ".claude/file-history", agentID, "0a1b@v1"), "old text", 0o600)
			},
			state: func(ws string) []string {
				p := ".claude/projects/" + claudeProject(ws) + "/" + agentID
				return []string{p + ".jsonl", p + "/subagents/agent-a1.jsonl", ".claude/file-history/" + agentID + "/0a1b@v1"}
			},
			secrets: []string{".claude/.credentials.json", ".claude.json"},
			foreign: func(ws string) []string {
				return []string{".claude/projects/" + claudeProject(ws+"-other") + "/11111111-19fa-41d2-8238-13269b9b3ca0.jsonl"}
			},
			hookFile: ".claude/settings.local.json",
			tool:     `{"session_id":"` + agentID + `","transcript_path":"%T","cwd":"%C","hook_event_name":"PostToolUse","tool_name":"Write","tool_use_id":"toolu_1"}`,
			stop:     `{"session_id":"` + agentID + `","transcript_path":"%T","cwd":"%C","hook_event_name":"Stop","last_assistant_message":"done"}`,
			resume:   "claude --resume " + agentID,
		},
		{
			name: "codex", id: agentID,
			session: func(t *testing.T, home, ws string, n int) {
				recs := append([]any{obj{"timestamp": "2026-12-27T10:00:00Z", "type": "session_meta", "payload": obj{"session_id": agentID, "id": agentID, "cwd": ws}}},
					turns(n, func(i int) any { return obj{"type": "turn_context", "payload": obj{"cwd": ws, "turn_id": i}} })...)
				write(t, filepath.Join(home, rollout), jsonl(t, recs...), 0o600)
			},
			state:   func(string) []string { return []string{rollout} },
			secrets: []string{".codex/auth.json", ".codex/config.toml"},
			foreign: func(string) []string {
				return []string{".codex/sessions/2026/12/27/rollout-2026-12-27T11-00-00-11111111-19fa-41d2-8238-13269b9b3ca0.jsonl"}
			},
			hookFile: ".codex/hooks.json",
			tool:     `{"session_id":"` + agentID + `","transcript_path":null,"cwd":"%C","hook_event_name":"PostToolUse","tool_name":"apply_patch","tool_use_id":"call_1"}`,
			stop:     `{"session_id":"` + agentID + `","transcript_path":null,"cwd":"%C","hook_event_name":"Stop","stop_hook_active":false}`,
			resume:   "codex resume -C . " + agentID,
		},
		{
			name: "opencode", id: "ses_4f2a1c",
			session: func(t *testing.T, _, ws string, n int) {
				write(t, filepath.Join(ws, ".tupley/opencode/ses_4f2a1c.json"), jsonl(t, obj{"info": obj{"id": "ses_4f2a1c", "directory": ws},
					"messages": turns(n, func(i int) any { return obj{"info": obj{"id": i, "role": "assistant"}} })}), 0o600)
			},
			state:    func(string) []string { return []string{"ws:.tupley/opencode/ses_4f2a1c.json"} },
			secrets:  []string{".local/share/opencode/opencode.db", ".local/share/opencode/auth.json"},
			hookFile: ".opencode/plugins/tupley.js",
			tool:     `{"hook_event_name":"tool","session_id":"ses_4f2a1c","tool_name":"bash","cwd":"%C"}`,
			stop:     `{"hook_event_name":"stop","session_id":"ses_4f2a1c","cwd":"%C"}`,
			resume:   "opencode --session",
		},
	}
}

func (c agentCase) read(t *testing.T, home, ws string) []string {
	t.Helper()
	var out []string
	for _, p := range c.state(ws) {
		full := filepath.Join(home, p)
		if in, ok := strings.CutPrefix(p, "ws:"); ok {
			full = filepath.Join(ws, in)
		}
		b, err := os.ReadFile(full)
		if err != nil {
			t.Fatalf("the agent would not find its state: %v", err)
		}
		out = append(out, string(b))
	}
	return out
}

func (c agentCase) payload(t *testing.T, p, home, ws, cwd string) string {
	return strings.NewReplacer("%C", inJSON(t, cwd), "%T", inJSON(t, filepath.Join(home, c.state(ws)[0]))).Replace(p)
}

// For every agent: init, hook saves, total loss, restore on another machine under
// another path, and a save there.
func TestAgents(t *testing.T) {
	for _, c := range agentCases() {
		t.Run(c.name, func(t *testing.T) {
			// The agents' own variables would move their directories.
			env := []string{pass, "CLAUDE_CONFIG_DIR=", "CLAUDE_PROJECT_DIR=", "CODEX_HOME=", "XDG_DATA_HOME=", "XDG_CONFIG_HOME="}
			store := tempDir(t)
			m := newMachine(t, env...)
			ws := filepath.Join(tempDir(t), "my_project v1")
			write(t, filepath.Join(ws, "a.txt"), "1", 0o644)
			write(t, filepath.Join(ws, "sub/b.txt"), "1", 0o644)
			c.session(t, m.home, ws, 1)
			for _, p := range c.secrets {
				write(t, filepath.Join(m.home, p), "SECRET", 0o600)
			}
			if c.foreign != nil {
				for _, p := range c.foreign(ws) {
					write(t, filepath.Join(m.home, p), jsonl(t, obj{"type": "session_meta", "cwd": ws + "-other", "payload": obj{"id": "x", "cwd": ws + "-other"}}), 0o600)
				}
			}

			// The agent is detected, and init says what it changed.
			out := m.ok(ws, "init", "--dir", store)
			if !strings.Contains(out, "agent      "+c.name) || !strings.Contains(out, "created "+filepath.Join(ws, c.hookFile)) {
				t.Errorf("init says:\n%s", out)
			}
			if (c.name == "codex") != strings.Contains(out, "trust") {
				t.Errorf("Codex needs a notice about trust, others do not:\n%s", out)
			}
			var st struct{ Session string }
			m.json(&st, ws, "status")

			// The first save comes from a hook that runs in a subdirectory.
			hook := func(m *machine, dir, payload string) {
				t.Helper()
				if r := m.exec(dir, payload, "save", "--hook"); r.code != 0 || r.out+r.err != "" {
					t.Fatalf("hook: %+v", r)
				}
			}
			hook(m, filepath.Join(ws, "sub"), c.payload(t, c.tool, m.home, ws, filepath.Join(ws, "sub")))
			state1 := c.read(t, m.home, ws)
			write(t, filepath.Join(ws, "a.txt"), "2", 0o644)
			c.session(t, m.home, ws, 2)
			hook(m, ws, c.payload(t, c.stop, m.home, ws, ws))
			state2 := c.read(t, m.home, ws)
			var log []meta.Step
			m.json(&log, ws, "log")
			if len(log) != 3 || log[2].Note != meta.NoteBaseline || log[0].Trigger != "stop" || log[1].Trigger != "tool" || log[0].AgentSessionID != c.id || log[0].Agent != c.name {
				b, _ := os.ReadFile(filepath.Join(m.home, ".tupley/logs/hook.log"))
				t.Fatalf("log: %+v\n%s", log, b)
			}

			// All is lost. Another machine already has other sessions.
			home := m.home
			os.RemoveAll(filepath.Dir(ws))
			for _, d := range []string{".claude", ".codex", ".local"} {
				os.RemoveAll(filepath.Join(home, d))
			}
			restore := func(step string, want []string, args ...string) (*machine, string) {
				t.Helper()
				n := newMachine(t, env...)
				dir := filepath.Join(tempDir(t), "other.place", "ws")
				var kept []string
				for _, p := range []string{".claude/projects/-somewhere/x.jsonl", ".claude/file-history/y/z", ".codex/sessions/2026/12/27/keep.jsonl", ".codex/auth.json"} {
					kept = append(kept, filepath.Join(n.home, p))
					write(t, filepath.Join(n.home, p), "mine", 0o600)
				}
				out := n.ok(n.home, append([]string{"restore", st.Session, "--dir", store, "--workspace", dir, "--step", step}, args...)...)
				if !strings.Contains(out, c.resume) {
					t.Errorf("restore does not say how to resume:\n%s", out)
				}
				if got := c.read(t, n.home, dir); strings.Join(got, "|") != strings.Join(want, "|") {
					t.Errorf("step %s state:\n%s\nwant\n%s", step, got, want)
				}
				if b, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(b) != map[string]string{"2": "1", "3": "2"}[step] {
					t.Errorf("a.txt is %q at step %s", b, step)
				}
				for _, p := range kept {
					if b, _ := os.ReadFile(p); string(b) != "mine" {
						t.Errorf("restore touched %s", p)
					}
				}
				filepath.WalkDir(n.home, func(p string, d os.DirEntry, err error) error {
					if err == nil && d.Type().IsRegular() {
						if b, _ := os.ReadFile(p); strings.Contains(string(b), "SECRET") || strings.Contains(string(b), "-other") {
							t.Errorf("%s came from somewhere it should not", p)
						}
					}
					return err
				})
				return n, dir
			}
			restore("2", state1)
			n, dir := restore("3", state2)
			if _, err := os.Stat(filepath.Join(dir, c.hookFile)); err != nil {
				t.Errorf("the hook is not installed after a restore: %v", err)
			}
			_, bare := restore("3", state2, "--no-hooks")
			if b, _ := os.ReadFile(filepath.Join(bare, c.hookFile)); strings.Contains(string(b), "tupley") {
				t.Errorf("--no-hooks left the old machine's hook: %s", b)
			}

			// A save before the agent has run here must not lose the conversation,
			// although its files still name the old path.
			if s := n.save(dir); s.Step != 4 || s.AgentSessionID != c.id {
				t.Errorf("save after restore: %+v", s)
			}
			o := newMachine(t, env...)
			third := filepath.Join(tempDir(t), "third")
			o.ok(o.home, "restore", st.Session, "--dir", store, "--workspace", third)
			if got := c.read(t, o.home, third); strings.Join(got, "|") != strings.Join(state2, "|") {
				t.Errorf("the conversation was lost on the second move: %s", got)
			}

			// Hooks can be managed on their own.
			if out := n.ok(dir, "hooks", "uninstall", "--agent", c.name); !strings.Contains(out, filepath.FromSlash(c.hookFile)) {
				t.Errorf("uninstall says %q", out)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, c.hookFile)); strings.Contains(string(b), "tupley") {
				t.Errorf("uninstall left %s", b)
			}
			if out := n.ok(dir, "hooks", "install", "--agent", c.name); !strings.Contains(out, filepath.FromSlash(c.hookFile)) {
				t.Errorf("install says %q", out)
			}
		})
	}
}

func TestInitAgentFlags(t *testing.T) {
	m := newMachine(t, pass, "CLAUDE_CONFIG_DIR=", "CODEX_HOME=")
	ws := tempDir(t)
	out := m.ok(ws, "init", "--dir", tempDir(t), "--agent", "codex", "--no-hooks")
	if _, err := os.Stat(filepath.Join(ws, ".codex")); err == nil || !strings.Contains(out, "agent      codex") {
		t.Errorf("--no-hooks: %v\n%s", err, out)
	}
	// A workspace can have the hooks of several agents.
	m.ok(ws, "hooks", "install")
	m.ok(ws, "hooks", "install", "--agent", "claude-code")
	if out := m.ok(ws, "status"); !strings.Contains(out, "installed for codex and claude-code") {
		t.Errorf("status:\n%s", out)
	}
	m.ok(ws, "hooks", "uninstall")
	for _, f := range []string{".codex/hooks.json", ".claude/settings.local.json"} {
		if _, err := os.Stat(filepath.Join(ws, f)); err == nil {
			t.Errorf("uninstall left %s", f)
		}
	}
	ws2 := tempDir(t)
	settings := filepath.Join(ws2, ".claude/settings.local.json")
	write(t, settings, `{"permissions":{"allow":["Bash(ls)"]}}`, 0o644)
	m.ok(ws2, "init", "--dir", tempDir(t), "--no-hooks")
	m.ok(ws2, "hooks", "install", "--agent", "claude-code")
	b, _ := os.ReadFile(settings)
	if !strings.Contains(string(b), "Bash(ls)") || hookLines(string(b)) != 5 {
		t.Errorf("settings: %s", b)
	}
	// Those of v0.2, which had none before a call, become complete with hooks install.
	write(t, settings, `{"hooks":{"PostToolUse":[{"hooks":[{"type":"command","command":"TUPLEY_HOOK_AGENT=claude-code '/old/tupley' save --hook >/dev/null || exit 1","timeout":120,"statusMessage":"Saving Tupley checkpoint"}]}]}}`, 0o644)
	m.ok(ws2, "hooks", "install", "--agent", "claude-code")
	b, _ = os.ReadFile(settings)
	if s := string(b); strings.Contains(s, "/old/") || hookLines(s) != 5 || !strings.Contains(s, "PreToolUse") {
		t.Errorf("settings after an update: %s", b)
	}
}

// Claude Code runs hooks in the directory of the last shell command, which can be
// outside the workspace.
func TestHookOutsideWorkspace(t *testing.T) {
	m := newMachine(t, pass, "CLAUDE_CONFIG_DIR=")
	ws, elsewhere := tempDir(t), tempDir(t)
	m.init(ws, "--dir", tempDir(t), "--agent", "claude-code", "--no-hooks")
	m.env = append(m.env, "CLAUDE_PROJECT_DIR="+ws)
	m.exec(elsewhere, `{"session_id":"abc","cwd":"`+inJSON(t, elsewhere)+`","hook_event_name":"PostToolUse","tool_name":"Bash"}`, "save", "--hook")
	if s := m.save(ws); s.Step != 2 {
		t.Errorf("the hook did not save: next step is %d", s.Step)
	}
}
