package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
)

const (
	sid  = "00893aaf-19fa-41d2-8238-13269b9b3ca0"
	sid2 = "11111111-2222-4333-8444-555555555555"
	sid3 = "99999999-2222-4333-8444-555555555555"
)

var bin = abs("/opt/my tools/tupley")

// abs is an absolute path written the POSIX way, as the system that runs the test
// writes it.
func abs(p string) string {
	if runtime.GOOS == "windows" {
		return `C:` + filepath.FromSlash(p)
	}
	return p
}

// setup returns a real (symlink-free) workspace and home, with the agents'
// location variables cleared.
func setup(t *testing.T, wsName string) (ws, home string) {
	t.Helper()
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CLAUDE_CODE_PROJECT_DIR_NAME", "CODEX_HOME", "XDG_DATA_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(k, "")
	}
	root := realPath(t.TempDir())
	ws, home = filepath.Join(root, "w", wsName), filepath.Join(root, "home")
	for _, d := range []string{ws, home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return ws, home
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func names(ps []StatePath) []string {
	var out []string
	for _, p := range ps {
		out = append(out, p.Name)
	}
	sort.Strings(out)
	return out
}

func jsonLine(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

// Expected values were produced by running the function found in the Claude
// Code 2.1.217 binary under Node.
func TestClaudeKey(t *testing.T) {
	for _, c := range []struct{ path, want string }{
		{"/Users/me/proj", "-Users-me-proj"},
		{"/home/user/work/my-repo", "-home-user-work-my-repo"},
		{"/w/my project", "-w-my-project"},
		{"/w/v1.2_final", "-w-v1-2-final"},
		{"/w/项目", "-w---"},
		{"/w/café", "-w-caf-"},
		{"/tmp/😀x/项目", "-tmp---x---"},
		{"/w/" + strings.Repeat("a", 197), "-w-" + strings.Repeat("a", 197)},
		{"/w/" + strings.Repeat("a", 198), "-w-" + strings.Repeat("a", 197) + "-ipsd09"},
		{`C:\Users\me\code\app`, "C--Users-me-code-app"},
		{"/srv/" + strings.Repeat("é b.", 60), "-srv-" + (strings.Repeat("--b-", 60))[:195] + "-6md9ff"},
	} {
		if got := claudeKey(c.path); got != c.want {
			t.Errorf("claudeKey(%q) = %q, want %q", c.path, got, c.want)
		}
	}
}

func TestClaudeStatePathsAndRestore(t *testing.T) {
	for _, wsName := range []string{"plain", "with space", "v1.2", "snake_case", "项目-é"} {
		t.Run(wsName, func(t *testing.T) {
			ws, home := setup(t, wsName)
			root := filepath.Join(home, ".claude")
			key := claudeKey(ws)
			write(t, filepath.Join(root, "projects", key, sid+".jsonl"), jsonLine(t, map[string]string{"cwd": ws}))
			// Started in a subdirectory: belongs to us.
			sub := filepath.Join(ws, "pkg", "api")
			write(t, filepath.Join(root, "projects", claudeKey(sub), sid2+".jsonl"),
				jsonLine(t, map[string]string{"type": "summary"})+jsonLine(t, map[string]string{"cwd": sub}))
			// A sibling whose key has the same prefix: does not.
			write(t, filepath.Join(root, "projects", claudeKey(ws+"-other"), sid3+".jsonl"), jsonLine(t, map[string]string{"cwd": ws + "-other"}))
			for _, id := range []string{sid, sid2, sid3} {
				write(t, filepath.Join(root, "file-history", id, "x@v1"), "x")
			}
			write(t, filepath.Join(root, "tasks", sid, "1.json"), "{}")
			write(t, filepath.Join(root, "tasks", sid3, "1.json"), "{}")

			saved := claudeCode{}.StatePaths(ws, home)
			want := []string{"claude-file-history." + sid, "claude-file-history." + sid2, "claude-projects", "claude-projects.sub-pkg-api", "claude-tasks." + sid}
			if got := names(saved); !reflect.DeepEqual(got, want) {
				t.Fatalf("names = %v, want %v", got, want)
			}

			ws2, home2 := abs("/srv/new place"), abs("/home/agent")
			key2 := "-srv-new-place"
			if runtime.GOOS == "windows" {
				key2 = "C--srv-new-place"
			}
			got := claudeCode{}.RestoreTargets(saved, ws2, home2)
			wantT := map[string]string{
				"claude-projects":             abs("/home/agent/.claude/projects/" + key2),
				"claude-projects.sub-pkg-api": abs("/home/agent/.claude/projects/" + key2 + "-pkg-api"),
				"claude-file-history." + sid:  abs("/home/agent/.claude/file-history/" + sid),
				"claude-file-history." + sid2: abs("/home/agent/.claude/file-history/" + sid2),
				"claude-tasks." + sid:         abs("/home/agent/.claude/tasks/" + sid),
			}
			if !reflect.DeepEqual(got, wantT) {
				t.Errorf("targets = %v\nwant %v", got, wantT)
			}
			if err := CheckRestore(claudeCode{}, saved, ws2, home2); err != nil {
				t.Error(err)
			}
			// Same machine, same path: every target is the original.
			for _, s := range saved {
				if got := (claudeCode{}).RestoreTargets(saved, ws, home)[s.Name]; got != s.Path {
					t.Errorf("%s: %s, want %s", s.Name, got, s.Path)
				}
			}
		})
	}
}

func TestClaudeSubdirSessionAfterRestore(t *testing.T) {
	ws, home := setup(t, "w")
	projects := filepath.Join(home, ".claude", "projects")
	old := jsonLine(t, map[string]string{"cwd": "/old/w/pkg/my_api"})
	write(t, filepath.Join(projects, claudeKey(ws)+"-pkg-my-api", sid+".jsonl"), old)
	write(t, filepath.Join(projects, claudeKey(ws)+"-gone", sid2+".jsonl"), old)
	if err := os.MkdirAll(filepath.Join(ws, "pkg", "my_api"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := []string{"claude-projects", "claude-projects.sub-pkg-my-api"}
	if got := names((claudeCode{}).StatePaths(ws, home)); !reflect.DeepEqual(got, want) {
		t.Errorf("names = %v, want %v", got, want)
	}
}

func TestClaudeRestoreLimits(t *testing.T) {
	_, home := setup(t, "w")
	saved := []StatePath{{Name: "claude-projects"}, {Name: "claude-projects.sub-pkg"}}
	err := CheckRestore(claudeCode{}, saved, "/"+strings.Repeat("d", 199), home)
	if !errors.Is(err, ErrNotRestorable) || !strings.Contains(err.Error(), "claude-projects.sub-pkg") {
		t.Errorf("err = %v", err)
	}
	// "e" + combining accent: Claude Code would normalise, we cannot.
	nfd := "/w/cafe\u0301"
	if err := CheckRestore(claudeCode{}, saved, nfd, home); !errors.Is(err, ErrNotRestorable) {
		t.Errorf("err = %v", err)
	}
	ws, home := setup(t, "cafe\u0301")
	if err := (claudeCode{}).InstallHooks(ws, home, bin); !errors.Is(err, ErrUnsupportedWorkspace) {
		t.Errorf("err = %v", err)
	}
}

func TestClaudeEnv(t *testing.T) {
	ws, home := setup(t, "w")
	t.Setenv("CLAUDE_CODE_PROJECT_DIR_NAME", "work")
	if got := (claudeCode{}).StatePaths(ws, home)[0].Path; got != filepath.Join(home, ".claude/projects", claudeKey(ws)) {
		t.Errorf("name must be ignored without CLAUDE_CONFIG_DIR, got %s", got)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", abs("/srv/tenant-a"))
	if got := (claudeCode{}).StatePaths(ws, home)[0].Path; got != abs("/srv/tenant-a/projects/work") {
		t.Errorf("got %s", got)
	}
}

func TestClaudeWorkspaceSymlink(t *testing.T) {
	ws, home := setup(t, "real")
	link := filepath.Join(filepath.Dir(ws), "link")
	if err := os.Symlink(ws, link); err != nil {
		t.Skip(err)
	}
	if got := (claudeCode{}).StatePaths(link, home)[0].Path; filepath.Base(got) != claudeKey(ws) {
		t.Errorf("got %s", got)
	}
}

func rollout(t *testing.T, home, id string, payload map[string]any, more ...string) string {
	rel := "2026/12/27/rollout-2026-12-27T10-00-00-" + id + ".jsonl"
	payload["id"] = id
	body := jsonLine(t, map[string]any{"timestamp": "2026-12-27T10:00:00Z", "type": "session_meta", "payload": payload})
	write(t, filepath.Join(home, ".codex/sessions", rel), body+strings.Join(more, ""))
	return codexSession + strings.ReplaceAll(rel, "/", ".")
}

func TestCodexStatePathsAndRestore(t *testing.T) {
	for _, wsName := range []string{"plain", "with space", "v1.2", "snake_case", "项目-é"} {
		t.Run(wsName, func(t *testing.T) {
			ws, home := setup(t, wsName)
			turn := func(cwd string) string {
				return jsonLine(t, map[string]any{"type": "turn_context", "payload": map[string]any{"cwd": cwd}})
			}
			filler := jsonLine(t, map[string]any{"type": "event_msg", "payload": map[string]any{"message": strings.Repeat("y", 300<<10)}})
			id := func(n string) string { return n + "0893aaf-19fa-41d2-8238-13269b9b3ca0" }
			want := []string{
				rollout(t, home, id("0"), map[string]any{"session_id": id("0"), "cwd": ws}),
				// subdirectory
				rollout(t, home, id("1"), map[string]any{"session_id": id("1"), "cwd": filepath.Join(ws, "sub")}),
				// started elsewhere, restored and resumed here; the record spans read chunks
				rollout(t, home, id("2"), map[string]any{"session_id": id("2"), "cwd": "/old/place", "history_base": map[string]any{"thread_id": id("4"), "ordinal": 3}},
					turn("/old/place"), filler, turn(ws), filler, filler),
				// subagent of session 2, still carrying the old cwd
				rollout(t, home, id("3"), map[string]any{"session_id": id("2"), "cwd": "/old/place"}),
				// history that session 2 is built on
				rollout(t, home, id("4"), map[string]any{"session_id": id("4"), "cwd": "/old/place"}),
			}
			rollout(t, home, id("5"), map[string]any{"session_id": id("5"), "cwd": ws + "-other"})
			rollout(t, home, id("6"), map[string]any{"session_id": id("6"), "cwd": ws + "-other"}, turn(ws), turn(ws+"-other"))
			write(t, filepath.Join(home, ".codex/auth.json"), "{}")

			saved := codex{}.StatePaths(ws, home)
			if got := names(saved); !reflect.DeepEqual(got, want) {
				t.Fatalf("names = %v\nwant %v", got, want)
			}
			targets := codex{}.RestoreTargets(saved, abs("/elsewhere"), abs("/home/agent"))
			if got := targets[want[0]]; got != abs("/home/agent/.codex/sessions/2026/12/27/rollout-2026-12-27T10-00-00-"+id("0")+".jsonl") {
				t.Errorf("target = %s", got)
			}
			if err := CheckRestore(codex{}, saved, abs("/elsewhere"), abs("/home/agent")); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestRestoreTargetsRejectHostileNames(t *testing.T) {
	setup(t, "w")
	for _, a := range All() {
		saved := []StatePath{
			{Name: "claude-projects.sub/../../x"}, {Name: "claude-projects.sub"}, {Name: "claude-tasks..."},
			{Name: "claude-file-history.../.credentials.json"},
			{Name: "codex-session.2026.12.27.rollout-/../../auth.json"}, {Name: "codex-session.auth.json"}, {Name: "unknown"},
		}
		if got := a.RestoreTargets(saved, "/w", "/h"); len(got) != 0 {
			t.Errorf("%s: %v", a.Name(), got)
		}
	}
}

func TestStatePathsExcludeCredentials(t *testing.T) {
	ws, home := setup(t, "w")
	secrets := []string{
		".claude/.credentials.json", ".claude.json", ".claude/.claude.json", ".claude/settings.json", ".claude/mcp-needs-auth-cache.json",
		".codex/auth.json", ".codex/config.toml", ".codex/state_5.sqlite",
		".local/share/opencode/opencode.db", ".local/share/opencode/opencode.db-wal", ".local/share/opencode/auth.json", ".local/share/opencode/mcp-auth.json",
	}
	for _, s := range secrets {
		write(t, filepath.Join(home, s), "secret")
	}
	write(t, filepath.Join(home, ".claude/projects", claudeKey(ws), sid+".jsonl"), jsonLine(t, map[string]string{"cwd": ws}))
	write(t, filepath.Join(home, ".claude/file-history", sid, "a"), "")
	rollout(t, home, sid, map[string]any{"cwd": ws})
	count := 0
	for _, a := range All() {
		for _, p := range a.StatePaths(ws, home) {
			for _, s := range secrets {
				if within(p.Path, filepath.Join(home, s)) {
					t.Errorf("%s: %s would capture %s", a.Name(), p.Path, s)
				}
			}
			_ = filepath.WalkDir(p.Path, func(f string, d os.DirEntry, err error) error {
				if err == nil {
					count++
					if IsCredentialFile(f) {
						t.Errorf("%s captures credential file %s", a.Name(), f)
					}
				}
				return nil
			})
		}
	}
	if count == 0 {
		t.Fatal("nothing captured, the test proves nothing")
	}
	for _, n := range []string{".credentials.json", "auth.json", "mcp-auth.json", ".claude.json", "opencode.db", "opencode-dev.db-wal"} {
		if !IsCredentialFile("/x/" + n) {
			t.Errorf("%s not recognised", n)
		}
	}
	if IsCredentialFile(sid + ".jsonl") {
		t.Error("transcript flagged as credential")
	}
}

const userHooks = `{
  "$schema": "https://json.schemastore.org/claude-code-settings.json",
  "zeta": 1.50,
  "alpha": {"b": 1, "a": "<x> & y"},
  "hooks": {
    "Stop": [{"hooks": [{"type": "command", "command": "say done"}]}],
    "PostToolUse": [
      {"matcher": "Write|Edit", "custom": true, "hooks": [{"type": "command", "command": "fmt.sh", "args": ["--x"]}]}
    ],
    "SessionStart": [{"hooks": [{"type": "http", "url": "http://localhost:1"}]}]
  }
}
`

func canonical(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("%v in %s", err, s)
	}
	return v
}

// The line for a POSIX shell. Its rules are the same wherever the test runs; what
// Windows gets instead is in TestWindowsHooks.
func TestCommandHooks(t *testing.T) {
	setWindowsHooks(t, false)
	for _, c := range []struct {
		a      Adapter
		file   string
		events []string
	}{
		{claudeCode{}, ".claude/settings.local.json", []string{"PreToolUse", "PostToolUse", "PostToolUseFailure", "UserPromptSubmit", "Stop"}},
		{codex{}, ".codex/hooks.json", []string{"PreToolUse", "PostToolUse", "UserPromptSubmit", "Stop"}},
	} {
		for name, initial := range map[string]string{"missing": "", "empty object": "{}", "blank": " \n", "existing": userHooks} {
			t.Run(c.a.Name()+"/"+name, func(t *testing.T) {
				ws, home := setup(t, "my proj")
				path := filepath.Join(ws, c.file)
				if name != "missing" {
					write(t, path, initial)
				}
				if err := c.a.InstallHooks(ws, home, bin); err != nil {
					t.Fatal(err)
				}
				once := read(t, path)
				for _, ev := range c.events {
					if got := tupleyCount(t, once, ev); got != 1 {
						t.Errorf("%s has %d tupley hooks", ev, got)
					}
				}
				if !strings.Contains(once, `"TUPLEY_HOOK_AGENT=`+c.a.Name()+` '`+inJSON(t, bin)+`' save --hook >/dev/null || exit 1"`) {
					t.Errorf("command missing in %s", once)
				}
				if name == "existing" {
					if !strings.Contains(once, `"zeta": 1.50`) || !strings.Contains(once, `"<x> & y"`) ||
						strings.Index(once, "zeta") > strings.Index(once, "alpha") {
						t.Errorf("user content was rewritten: %s", once)
					}
					// Codex ties hook trust to the position in the list.
					hooks := canonical(t, once).(map[string]any)["hooks"].(map[string]any)
					before := canonical(t, userHooks).(map[string]any)["hooks"].(map[string]any)
					for ev, v := range before {
						if !reflect.DeepEqual(hooks[ev].([]any)[0], v.([]any)[0]) {
							t.Errorf("%s: user hook moved or changed", ev)
						}
					}
					if st, _ := os.Stat(path); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 { // Windows has no such bits
						t.Errorf("mode changed to %v", st.Mode())
					}
				}
				if err := c.a.InstallHooks(ws, home, bin); err != nil {
					t.Fatal(err)
				}
				if again := read(t, path); again != once {
					t.Errorf("second install changed the file:\n%s", again)
				}
				// A moved binary replaces the old entry.
				if err := c.a.InstallHooks(ws, home, abs("/new/tupley")); err != nil {
					t.Fatal(err)
				}
				if s := read(t, path); strings.Contains(s, "my tools") || tupleyCount(t, s, "Stop") != 1 {
					t.Errorf("stale hook left: %s", s)
				}
				if err := c.a.UninstallHooks(ws, home); err != nil {
					t.Fatal(err)
				}
				if name == "existing" {
					if got := read(t, path); !reflect.DeepEqual(canonical(t, got), canonical(t, userHooks)) {
						t.Errorf("uninstall left %s", got)
					}
				} else if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("file should be gone: %v", err)
				}
				if err := c.a.UninstallHooks(ws, home); err != nil {
					t.Error(err)
				}
				if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".tupley-*")); len(left) != 0 {
					t.Errorf("temp files left: %v", left)
				}
			})
		}
		for _, bad := range []string{"{", "[]", `{"hooks": []}`, `{"hooks": {"Stop": {}}}`, "// c\n{}"} {
			ws, home := setup(t, "w")
			path := filepath.Join(ws, c.file)
			write(t, path, bad)
			if err := c.a.InstallHooks(ws, home, bin); err == nil {
				t.Errorf("%s: no error for %s", c.a.Name(), bad)
			}
			if got := read(t, path); got != bad {
				t.Errorf("%s: file changed to %s", c.a.Name(), got)
			}
		}
	}
}

// setWindowsHooks says for one test for which kind of system hooks are written.
func setWindowsHooks(t *testing.T, v bool) {
	old := windowsHooks
	windowsHooks = v
	t.Cleanup(func() { windowsHooks = old })
}

// inJSON is a string as it stands between the quotes in a JSON file.
func inJSON(t *testing.T, s string) string {
	t.Helper()
	return strings.Trim(strings.TrimSpace(jsonLine(t, s)), `"`)
}

func tupleyCount(t *testing.T, file, event string) int {
	var f struct {
		Hooks map[string][]struct {
			Hooks []json.RawMessage `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(file), &f); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, g := range f.Hooks[event] {
		for _, h := range g.Hooks {
			if isTupleyHandler(h) {
				n++
			}
		}
	}
	return n
}

func TestInstallKeepsHandlersInSharedGroup(t *testing.T) {
	ws, home := setup(t, "w")
	path := filepath.Join(ws, ".claude/settings.local.json")
	write(t, path, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"tupley save --hook"},{"type":"command","command":"mine"}]}]}}`)
	if err := (claudeCode{}).UninstallHooks(ws, home); err != nil {
		t.Fatal(err)
	}
	want := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"mine"}]}]}}`
	if got := read(t, path); !reflect.DeepEqual(canonical(t, got), canonical(t, want)) {
		t.Errorf("got %s", got)
	}
}

func TestInstallThroughSymlink(t *testing.T) {
	ws, home := setup(t, "w")
	real := filepath.Join(home, "dotfiles.json")
	write(t, real, "{}")
	path := filepath.Join(ws, ".claude/settings.local.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, path); err != nil {
		t.Skip(err)
	}
	if err := (claudeCode{}).InstallHooks(ws, home, bin); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Lstat(path); st.Mode()&os.ModeSymlink == 0 || !strings.Contains(read(t, real), "save --hook") {
		t.Error("symlink was replaced")
	}
}

func TestInstallRejectsBadBinary(t *testing.T) {
	ws, home := setup(t, "w")
	for _, a := range All() {
		for _, b := range []string{"", "./tupley", "bin/tupley", abs("/x\n/tupley")} {
			if err := a.InstallHooks(ws, home, b); err == nil {
				t.Errorf("%s accepted %q", a.Name(), b)
			}
		}
	}
}

// The installed command must swallow stdout and never exit with 2, whatever
// the binary does (a Go panic exits with 2).
func TestHookCommandExitCode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's here")
	for code, want := range map[string]int{"0": 0, "2": 1} {
		p := filepath.Join(dir, "tupley"+code)
		write(t, p, "#!/bin/sh\necho noise\nexit "+code+"\n")
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
		cmd, err := hookCommand("x", p)
		if err != nil {
			t.Fatal(err)
		}
		c := exec.Command("sh", "-c", cmd)
		out, _ := c.Output()
		if len(out) != 0 || c.ProcessState.ExitCode() != want {
			t.Errorf("code %s: exit %d, stdout %q", code, c.ProcessState.ExitCode(), out)
		}
	}
}

func TestParseHook(t *testing.T) {
	// Claude Code samples: https://code.claude.com/docs/en/hooks.md
	// Codex: built from hooks/schema/generated/*.input.schema.json at rust-v0.180.0
	for _, c := range []struct {
		name  string
		a     Adapter
		in    string
		want  HookEvent
		isErr error // nil with a zero want means any error
	}{
		{"claude tool", claudeCode{}, `{"session_id":"abc123","transcript_path":"/Users/.../.claude/projects/.../00893aaf-19fa-41d2-8238-13269b9b3ca0.jsonl","cwd":"/Users/...","permission_mode":"default","hook_event_name":"PostToolUse","tool_name":"Write","tool_input":{"file_path":"/path/to/file.txt","content":"file content"},"tool_response":{"filePath":"/path/to/file.txt","type":"create"},"tool_use_id":"toolu_01ABC123...","duration_ms":12}`,
			HookEvent{AgentSessionID: "abc123", Trigger: "tool", ToolName: "Write", Cwd: "/Users/..."}, nil},
		{"claude failure", claudeCode{}, `{"session_id":"abc123","cwd":"/Users/...","permission_mode":"default","hook_event_name":"PostToolUseFailure","tool_name":"Bash","tool_input":{"command":"npm test"},"tool_use_id":"toolu_01ABC123...","error":"Exit code 1\nError: Cannot find module 'express'","is_interrupt":false,"duration_ms":4187}`,
			HookEvent{AgentSessionID: "abc123", Trigger: "tool", ToolName: "Bash", Cwd: "/Users/..."}, nil},
		{"claude stop", claudeCode{}, `{"session_id":"abc123","transcript_path":"~/.claude/projects/.../00893aaf-19fa-41d2-8238-13269b9b3ca0.jsonl","cwd":"/Users/...","permission_mode":"default","hook_event_name":"Stop","stop_hook_active":true,"last_assistant_message":"I've completed the refactoring. Here's a summary...","background_tasks":[],"session_crons":[]}`,
			HookEvent{AgentSessionID: "abc123", Trigger: "stop", ToolName: "", Cwd: "/Users/..."}, nil},
		{"claude before", claudeCode{}, `{"session_id":"abc123","cwd":"/w","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"},"tool_use_id":"toolu_01"}`,
			HookEvent{AgentSessionID: "abc123", Trigger: "before-call", ToolName: "Bash", Cwd: "/w"}, nil},
		{"claude before a tool that reads", claudeCode{}, `{"session_id":"abc123","cwd":"/w","hook_event_name":"PreToolUse","tool_name":"Read","tool_use_id":"toolu_01"}`, HookEvent{}, ErrUnsupportedEvent},
		{"claude prompt", claudeCode{}, `{"session_id":"abc123","cwd":"/w","hook_event_name":"UserPromptSubmit","prompt":"clean up"}`,
			HookEvent{AgentSessionID: "abc123", Trigger: "before-prompt", Cwd: "/w"}, nil},
		{"codex before", codex{}, `{"session_id":"` + sid + `","transcript_path":null,"cwd":"/w","hook_event_name":"PreToolUse","model":"m","permission_mode":"default","turn_id":"t1","tool_name":"Bash","tool_input":{"command":"ls"},"tool_use_id":"call_1"}`,
			HookEvent{AgentSessionID: sid, Trigger: "before-call", ToolName: "Bash", Cwd: "/w"}, nil},
		{"codex prompt", codex{}, `{"session_id":"` + sid + `","transcript_path":null,"cwd":"/w","hook_event_name":"UserPromptSubmit","model":"m","permission_mode":"default","turn_id":"t1","prompt":"p"}`,
			HookEvent{AgentSessionID: sid, Trigger: "before-prompt", Cwd: "/w"}, nil},
		{"claude other event", claudeCode{}, `{"session_id":"abc123","cwd":"/Users/...","hook_event_name":"SessionEnd","reason":"other"}`, HookEvent{}, ErrUnsupportedEvent},
		{"claude hostile id", claudeCode{}, `{"session_id":"../../x","cwd":"/w","hook_event_name":"Stop"}`, HookEvent{}, nil},
		{"claude no tool", claudeCode{}, `{"session_id":"abc123","cwd":"/w","hook_event_name":"PostToolUse"}`, HookEvent{}, nil},
		{"not json", claudeCode{}, `hello`, HookEvent{}, nil},
		{"empty", codex{}, ``, HookEvent{}, nil},
		{"codex tool", codex{}, `{"session_id":"` + sid + `","transcript_path":null,"cwd":"/w","hook_event_name":"PostToolUse","model":"m","permission_mode":"default","turn_id":"t1","tool_name":"apply_patch","tool_input":{"command":"*** Begin Patch"},"tool_response":"ok","tool_use_id":"call_1"}`,
			HookEvent{AgentSessionID: sid, Trigger: "tool", ToolName: "apply_patch", Cwd: "/w"}, nil},
		{"codex stop", codex{}, `{"session_id":"` + sid + `","transcript_path":null,"cwd":"/w","hook_event_name":"Stop","model":"m","permission_mode":"default","turn_id":"t1","stop_hook_active":false,"last_assistant_message":null}`,
			HookEvent{AgentSessionID: sid, Trigger: "stop", ToolName: "", Cwd: "/w"}, nil},
		{"opencode tool", openCode{}, `{"hook_event_name":"tool","session_id":"ses_4f2a1c","tool_name":"bash","cwd":"/w"}`, HookEvent{AgentSessionID: "ses_4f2a1c", Trigger: "tool", ToolName: "bash", Cwd: "/w"}, nil},
		{"opencode stop", openCode{}, `{"hook_event_name":"stop","session_id":"ses_4f2a1c","cwd":"/w"}`, HookEvent{AgentSessionID: "ses_4f2a1c", Trigger: "stop", ToolName: "", Cwd: "/w"}, nil},
		{"opencode export failed", openCode{}, `{"hook_event_name":"stop","session_id":"ses_4f2a1c","cwd":"/w","export_error":"boom"}`, HookEvent{}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.a.ParseHook([]byte(c.in))
			got.Written, got.ToolCallID = nil, ""
			if !reflect.DeepEqual(got, c.want) || (err == nil) != (c.want.AgentSessionID != "") || (c.isErr != nil && !errors.Is(err, c.isErr)) {
				t.Errorf("got %+v, %v", got, err)
			}
		})
	}
}

// The hook can fire before the transcript is complete.
func TestClaudeWritten(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	event := func(rest string) func() bool {
		t.Helper()
		ev, err := claudeCode{}.ParseHook([]byte(`{"session_id":"abc","cwd":"/w","transcript_path":"` + inJSON(t, p) + `",` + rest + `}`))
		if err != nil {
			t.Fatal(err)
		}
		return ev.Written
	}
	tool := event(`"hook_event_name":"PostToolUse","tool_name":"Bash","tool_use_id":"toolu_2"`)
	stop := event(`"hook_event_name":"Stop","last_assistant_message":"Done \"now\".\nBye"`)
	if event(`"hook_event_name":"PostToolUse","tool_name":"Bash","tool_use_id":"toolu_2","agent_id":"a1"`) != nil {
		t.Error("a subagent's call is not in the main transcript")
	}
	if event(`"hook_event_name":"Stop"`) != nil {
		t.Error("nothing to look for")
	}
	user := `{"type":"user","message":{"role":"user","content":"go"}}` + "\n"
	said := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Done \"now\".\nBye"}]}}` + "\n"
	call := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_2","name":"Bash","input":{}}]}}` + "\n"
	result := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":"x"}]}}` + "\n"
	for _, c := range []struct {
		what, text string
		tool, stop bool
	}{
		{"prompt only", user, false, false},
		{"same answer to an earlier prompt", user + said + user, false, false},
		{"call written", user + call, true, false},
		{"result written", user + call + result, true, false},
		{"answer half written", user + call + result + said[:len(said)-9], true, false},
		{"complete", user + call + result + said + `{"type":"last-prompt"}` + "\n", true, true},
	} {
		write(t, p, c.text)
		if tool() != c.tool || stop() != c.stop {
			t.Errorf("%s: tool %v, stop %v", c.what, tool(), stop())
		}
	}
	os.Remove(p)
	if tool() || stop() {
		t.Error("no transcript")
	}
}

// Record shapes as written by codex-cli 0.180.0-alpha.5.1.
func TestCodexWritten(t *testing.T) {
	p := filepath.Join(t.TempDir(), "r.jsonl")
	event := func(rest string) func() bool {
		t.Helper()
		ev, err := codex{}.ParseHook([]byte(`{"session_id":"` + sid + `","cwd":"/w","transcript_path":"` + inJSON(t, p) + `",` + rest + `}`))
		if err != nil {
			t.Fatal(err)
		}
		return ev.Written
	}
	tool := event(`"hook_event_name":"PostToolUse","tool_name":"Bash","tool_use_id":"exec-2"`)
	stop := event(`"hook_event_name":"Stop","last_assistant_message":"Done.\nBye"`)
	if event(`"hook_event_name":"Stop","last_assistant_message":null`) != nil {
		t.Error("nothing to look for")
	}
	started := `{"type":"event_msg","payload":{"type":"task_started"}}` + "\n"
	call := `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"exec-2"}}}` + "\n"
	said := `{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done.\nBye"}]}}` + "\n"
	for _, c := range []struct {
		what, text string
		tool, stop bool
	}{
		{"started", started, false, false},
		{"same answer in an earlier turn", started + said + started, false, false},
		{"call written", started + call, true, false},
		{"answer half written", started + call + said[:len(said)-9], true, false},
		{"complete", started + call + said + `{"type":"event_msg","payload":{"type":"token_count"}}` + "\n", true, true},
	} {
		write(t, p, c.text)
		if tool() != c.tool || stop() != c.stop {
			t.Errorf("%s: tool %v, stop %v", c.what, tool(), stop())
		}
	}
}

func TestCodexTrustNotice(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's here")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Let a shell take the flags apart.
	_, flags, _ := strings.Cut(CodexTrustNotice(dir), "every codex command instead: ")
	out, err := exec.Command("sh", "-c", `printf '%s|' `+flags).Output()
	want := `--dangerously-bypass-hook-trust|-c|projects={"` + realPath(dir) + `"={trust_level="trusted"}}|`
	if err != nil || string(out) != want {
		t.Errorf("got %s, %v\nwant %s", out, err, want)
	}
}

// The form for Windows, the same wherever the test runs.
func TestCodexTrustWindows(t *testing.T) {
	for dir, want := range map[string]string{
		`C:\Users\Jo Smith\app`: `"projects={'C:\Users\Jo Smith\app'={trust_level='trusted'}}"`,
		`C:\it's`:               `'projects={"C:\\it'\''s"={trust_level="trusted"}}'`,
	} {
		if got := codexTrust(dir, true); got != want {
			t.Errorf("%s: %s, want %s", dir, got, want)
		}
	}
}

func TestResumeCommand(t *testing.T) {
	for _, a := range All() {
		cmd := a.ResumeCommand(sid)
		if len(cmd) == 0 || cmd[len(cmd)-1] != sid {
			t.Errorf("%s: %v", a.Name(), cmd)
		}
		for _, bad := range []string{"", "--last", "a b", "$(x)", "../x"} {
			if got := a.ResumeCommand(bad); got != nil {
				t.Errorf("%s accepted %q: %v", a.Name(), bad, got)
			}
		}
	}
}

func TestRegistryAndDetect(t *testing.T) {
	ws, home := setup(t, "w")
	if _, ok := Get("nope"); ok {
		t.Error("unknown agent found")
	}
	for _, a := range All() {
		if got, ok := Get(a.Name()); !ok || got != a {
			t.Errorf("Get(%s)", a.Name())
		}
		if a.Detect(ws, home) {
			t.Errorf("%s detected in an empty home", a.Name())
		}
	}
	found := func() string {
		var n []string
		for _, a := range DetectAll(ws, home) {
			n = append(n, a.Name())
		}
		return strings.Join(n, ",")
	}
	write(t, filepath.Join(home, ".claude/settings.json"), "{}")
	write(t, filepath.Join(home, ".codex/config.toml"), "")
	if got := found(); got != "claude-code,codex" {
		t.Errorf("installed only: %s", got)
	}
	rollout(t, home, sid, map[string]any{"cwd": ws})
	if got := found(); got != "codex" {
		t.Errorf("a session in this workspace must win: %s", got)
	}
	write(t, filepath.Join(ws, "opencode.json"), "{}")
	if got := found(); got != "codex,opencode" {
		t.Errorf("got %s", got)
	}
}

func TestOpenCodeInstall(t *testing.T) {
	ws, home := setup(t, "my 项目")
	a := openCode{}
	other := filepath.Join(ws, ".opencode/plugins/other.js")
	write(t, other, "user")
	path := openCodePluginPath(ws)
	for range 2 {
		if err := a.InstallHooks(ws, home, bin); err != nil {
			t.Fatal(err)
		}
	}
	if s := read(t, path); !strings.Contains(s, `const TUPLEY = "`+inJSON(t, bin)+`"`) || strings.Contains(s, "__TUPLEY_BIN__") {
		t.Errorf("binary path not set: %s", s)
	}
	if got := read(t, filepath.Join(ws, ".tupley/opencode/.gitignore")); got != "*\n" {
		t.Errorf("gitignore = %q", got)
	}
	if err := a.UninstallHooks(ws, home); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) || read(t, other) != "user" {
		t.Error("uninstall removed the wrong files")
	}
	write(t, path, "export default {}")
	if err := a.InstallHooks(ws, home, bin); err == nil {
		t.Error("overwrote a file that is not ours")
	}
	if err := a.UninstallHooks(ws, home); err != nil || read(t, path) != "export default {}" {
		t.Error("removed a file that is not ours")
	}
	saved := a.StatePaths(ws, home)
	if got := a.RestoreTargets(saved, abs("/new/ws"), home)[openCodeSessions]; got != abs("/new/ws/.tupley/opencode") {
		t.Errorf("target = %s", got)
	}
}

// script writes an executable shell script.
func script(t *testing.T, path, body string) {
	write(t, path, "#!/bin/sh\n"+body)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeHome is set for the processes of TestOpenCodePlugin on Windows, where a shell
// script is no program: there this test binary plays tupley and opencode.
const fakeHome = "TUPLEY_TEST_FAKE_HOME"

func TestMain(m *testing.M) {
	if home := os.Getenv(fakeHome); home != "" {
		os.Exit(fake(home, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fake(home string, args []string) int {
	record := func(name, line string) {
		f, err := os.OpenFile(filepath.Join(home, name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			panic(err)
		}
		defer f.Close()
		if _, err := f.WriteString(line + "\n"); err != nil {
			panic(err)
		}
	}
	switch line := strings.Join(args, " "); {
	case line == "save --hook":
		b, _ := io.ReadAll(os.Stdin)
		record("log", string(b))
		return 2
	case line == "session export ses_root":
		if _, err := os.Stat(filepath.Join(home, "fail")); err == nil {
			fmt.Fprintln(os.Stderr, "nope")
			return 1
		}
		fmt.Println(`{"info":{"id":"ses_root"},"messages":[]}`)
		return 0
	case strings.HasPrefix(line, "session import ") || strings.HasPrefix(line, "--session "):
		wd, _ := os.Getwd()
		record("resume", wd+"|"+line)
		return 0
	}
	return 9
}

// fakePrograms returns a tupley.exe and an opencode.cmd, which is what npm installs.
func fakePrograms(t *testing.T, home string) (tupley, openCode string) {
	t.Helper()
	t.Setenv(fakeHome, home)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	openCode = filepath.Join(home, "bin", "opencode.cmd")
	write(t, openCode, "@\""+self+"\" %*\r\n")
	return self, openCode
}

// Runs the generated plugin under Node with a stand-in for the OpenCode API
// and fake binaries. It checks our side of the contract, not OpenCode itself.
func TestOpenCodePlugin(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("needs node")
	}
	ws, home := setup(t, "my 项目")
	tupley, oc := filepath.Join(home, "bin/tupley"), filepath.Join(home, "bin/opencode")
	log := filepath.Join(home, "log")
	if runtime.GOOS == "windows" {
		tupley, oc = fakePrograms(t, home)
	} else {
		script(t, tupley, `[ "$*" = "save --hook" ] || exit 9; cat >> "`+log+`"; echo >> "`+log+`"; exit 2`+"\n")
		script(t, oc, `[ "$1 $2 $3" = "session export ses_root" ] || exit 9; [ -e "`+home+`/fail" ] && { echo nope >&2; exit 1; }; echo '{"info":{"id":"ses_root"},"messages":[]}'`+"\n")
	}
	if err := (openCode{}).InstallHooks(ws, home, tupley); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(ws, ".opencode/package.json"), `{"type":"module"}`)
	driver := filepath.Join(home, "driver.mjs")
	write(t, driver, `
import { pathToFileURL } from "node:url"
import { writeFileSync } from "node:fs"
const plugin = (await import(pathToFileURL(process.argv[2]))).default
if (plugin.id !== "tupley") throw new Error("id")
const hooks = {}
const hook = async (name, fn) => { hooks[name] = fn }
await plugin.setup({
  location: { directory: "/w/sub" },
  tool: { hook },
  session: { hook, get: async ({ sessionID }) => ({ id: sessionID, parentID: sessionID === "ses_child" ? "ses_root" : undefined }) },
})
await hooks["experimental.step"]({ sessionID: "ses_root", first: true, messages: [] }) // no tool yet: no save
await hooks["execute.after"]({ sessionID: "ses_child", tool: "bash", status: "completed" })
await hooks["experimental.step"]({ sessionID: "ses_child", first: false, messages: [] })
await hooks["experimental.idle"]({ sessionID: "ses_root", background: [] })
writeFileSync(process.argv[3], "")
await hooks["experimental.idle"]({ sessionID: "ses_root", background: [] })
`)
	cmd := exec.Command(node, driver, openCodePluginPath(ws), filepath.Join(home, "fail"))
	cmd.Env = append(os.Environ(), "TUPLEY_OPENCODE_BIN="+oc)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(read(t, log)), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d saves: %v", len(lines), lines)
	}
	for i, want := range []HookEvent{{AgentSessionID: "ses_root", Trigger: "tool", ToolName: "bash", Cwd: "/w/sub"}, {AgentSessionID: "ses_root", Trigger: "stop", Cwd: "/w/sub"}} {
		if got, err := (openCode{}).ParseHook([]byte(lines[i])); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("save %d: %+v, %v", i, got, err)
		}
	}
	if _, err := (openCode{}).ParseHook([]byte(lines[2])); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("a failed export must be reported, got %v", err)
	}
	entries, _ := os.ReadDir(filepath.Join(ws, ".tupley/opencode"))
	if len(entries) != 2 { // .gitignore and ses_root.json
		t.Errorf("exports: %v", entries)
	}

	// The resume command imports that export before it opens the session.
	if runtime.GOOS != "windows" {
		script(t, oc, `echo "$PWD|$*" >> "`+home+`/resume"`+"\n")
	}
	argv := openCode{}.ResumeCommand("ses_root")
	resume := exec.Command(argv[0], argv[1:]...)
	resume.Dir = ws
	resume.Env = append(os.Environ(), "PATH="+filepath.Dir(oc)+string(os.PathListSeparator)+os.Getenv("PATH"), "PWD="+ws)
	if out, err := resume.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := ws + "|session import .tupley/opencode/ses_root.json --directory " + ws + "\n" + ws + "|--session ses_root\n"
	if got := read(t, filepath.Join(home, "resume")); got != want {
		t.Errorf("resume ran:\n%swant:\n%s", got, want)
	}
	argv = openCode{}.ResumeCommand("ses_missing")
	missing := exec.Command(argv[0], argv[1:]...)
	missing.Dir = ws
	if err := missing.Run(); err == nil {
		t.Error("resume without an export must fail")
	}
}
