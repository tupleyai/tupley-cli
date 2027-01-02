package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

type codex struct{}

const codexSession = "codex-session."

var (
	codexName = regexp.MustCompile(`^(\d{4})\.(\d{2})\.(\d{2})\.(rollout-[A-Za-z0-9_-]+\.jsonl)$`)
	codexRel  = regexp.MustCompile(`^(\d{4})/(\d{2})/(\d{2})/(rollout-[A-Za-z0-9_-]+\.jsonl)$`)
	uuidRe    = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
)

func (codex) Name() string { return "codex" }

func codexHome(home string) string { return envDir("CODEX_HOME", filepath.Join(home, ".codex")) }

func (c codex) usedHere(workspace, home string) bool {
	return isDir(filepath.Join(workspace, ".codex")) || len(c.StatePaths(workspace, home)) > 0
}

func (c codex) Detect(workspace, home string) bool {
	return isDir(codexHome(home)) || isDir(filepath.Join(workspace, ".codex"))
}

type codexRollout struct {
	rel     string // YYYY/MM/DD/rollout-....jsonl
	path    string
	session string   // root thread ID, shared with subagent threads
	bases   []string // IDs of rollouts this one inherits history from
	match   bool
}

// StatePaths returns the individual rollout files of this workspace. Codex
// stores the sessions of all workspaces together by date, so capturing the
// whole directory would leak other projects into the checkpoint.
func (codex) StatePaths(workspace, home string) []StatePath {
	ws := realPath(workspace)
	root := filepath.Join(codexHome(home), "sessions")
	var all []*codexRollout
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil // unreadable or irrelevant entries are skipped
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if codexRel.MatchString(rel) {
			if r := readCodexRollout(p, ws); r != nil {
				r.rel = rel
				all = append(all, r)
			}
		}
		return nil
	})

	// Pull in subagent threads of a matching session and inherited history.
	for again := true; again; {
		again = false
		for _, r := range all {
			if !r.match {
				continue
			}
			for _, o := range all {
				if !o.match && (r.session != "" && o.session == r.session || containsAny(o.rel, r.bases)) {
					o.match, again = true, true
				}
			}
		}
	}
	var out []StatePath
	for _, r := range all {
		if r.match {
			out = append(out, StatePath{codexSession + strings.ReplaceAll(r.rel, "/", "."), r.path, true})
		}
	}
	return out
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// readCodexRollout reads the header line and decides whether the session
// belongs to ws. The header keeps the cwd of the first run, so a session that
// was resumed elsewhere is recognised by its latest turn_context record.
func readCodexRollout(path, ws string) *codexRollout {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	line, err := bufio.NewReader(io.LimitReader(f, 16<<20)).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	var head struct {
		Type    string `json:"type"`
		Payload struct {
			SessionID   string          `json:"session_id"`
			ID          string          `json:"id"`
			Cwd         string          `json:"cwd"`
			HistoryBase json.RawMessage `json:"history_base"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &head) != nil || head.Type != "session_meta" {
		return nil
	}
	r := &codexRollout{path: path, session: head.Payload.SessionID, bases: uuidRe.FindAllString(string(head.Payload.HistoryBase), -1)}
	if r.session == "" {
		r.session = head.Payload.ID
	}
	inside := func(cwd string) bool { return filepath.IsAbs(cwd) && within(ws, realPath(cwd)) }
	if r.match = inside(head.Payload.Cwd); r.match {
		return r
	}
	// Codex compresses rollouts after seven days, so older plain files are not
	// in use and need no closer look.
	if st, err := f.Stat(); err == nil && time.Since(st.ModTime()) < 7*24*time.Hour {
		r.match = inside(lastTurnCwd(f, st.Size()))
	}
	return r
}

// lastTurnCwd scans backwards for the newest turn_context record.
func lastTurnCwd(f io.ReaderAt, size int64) string {
	const chunk, limit = 256 << 10, 64 << 20
	var tail []byte // start of the line that begins before the current chunk
	for end := size; end > 0 && size-end < limit; {
		start := max(end-chunk, 0)
		buf := make([]byte, end-start, end-start+int64(len(tail)))
		if _, err := f.ReadAt(buf, start); err != nil && !errors.Is(err, io.EOF) {
			return ""
		}
		buf = append(buf, tail...)
		lines := bytes.Split(buf, []byte("\n"))
		first := 1
		if start == 0 {
			first = 0
		}
		for i := len(lines) - 1; i >= first; i-- {
			if !bytes.Contains(lines[i], []byte(`"turn_context"`)) {
				continue
			}
			var rec struct {
				Type    string `json:"type"`
				Payload struct {
					Cwd string `json:"cwd"`
				} `json:"payload"`
			}
			if json.Unmarshal(lines[i], &rec) == nil && rec.Type == "turn_context" && rec.Payload.Cwd != "" {
				return rec.Payload.Cwd
			}
		}
		tail, end = lines[0], start
	}
	return ""
}

func (codex) RestoreTargets(saved []StatePath, workspace, home string) map[string]string {
	out := map[string]string{}
	for _, s := range saved {
		if rest, ok := strings.CutPrefix(s.Name, codexSession); ok {
			if m := codexName.FindStringSubmatch(rest); m != nil {
				out[s.Name] = filepath.Join(codexHome(home), "sessions", m[1], m[2], m[3], m[4])
			}
		}
	}
	return out
}

func codexHooks(workspace string) string { return filepath.Join(workspace, ".codex", "hooks.json") }

// InstallHooks writes the project hook file. Codex runs it only after the user
// has trusted both the project and the hook; see CodexTrustNotice.
func (codex) InstallHooks(workspace, home, tupleyBin string) error {
	spec, err := newHookSpec("codex", tupleyBin)
	if err != nil {
		return err
	}
	return editHookFile(codexHooks(workspace), []hookEvent{
		{"PreToolUse", "", beforeTimeout}, {"PostToolUse", "", hookTimeout}, // its matchers cannot say "all but these"
		{"UserPromptSubmit", "", beforeTimeout}, {"Stop", "", hookTimeout},
	}, spec)
}

// CodexTrustNotice must be shown after InstallHooks, and again after a restore
// to another path or machine. Until the user acts on it, no checkpoint is made.
//
// The flags for unattended runs change nothing outside that run. The table must
// be written inline: Codex accepts -c 'projects."/path".trust_level=...' too, but
// silently ignores it.
func CodexTrustNotice(workspace string) string {
	return "Codex skips new hooks until you trust them. Start codex in this workspace, " +
		"trust the project, then open /hooks and trust the Tupley hooks. " +
		"For unattended runs where you control the hook files, pass these flags to every codex command instead: " +
		"--dangerously-bypass-hook-trust -c " + codexTrust(realPath(workspace), runtime.GOOS == "windows")
}

// codexTrust is the table that trusts a directory, quoted for a shell.
func codexTrust(dir string, windows bool) string {
	// Windows PowerShell drops double quotes inside of an argument. TOML takes single
	// quotes too, and then PowerShell, cmd.exe and Git Bash all read the line alike.
	if windows && !strings.ContainsAny(dir, "'$`") {
		return `"projects={'` + dir + `'={trust_level='trusted'}}"`
	}
	return shellQuote(fmt.Sprintf(`projects={%s={trust_level="trusted"}}`, encode(dir)))
}

func (codex) UninstallHooks(workspace, home string) error {
	return editHookFile(codexHooks(workspace), nil, nil)
}

func (codex) ParseHook(stdin []byte) (HookEvent, error) {
	ev, err := parseCommandHook("codex", stdin, map[string]string{
		"PostToolUse": TriggerTool, "Stop": TriggerStop, "PreToolUse": TriggerBeforeCall, "UserPromptSubmit": TriggerBeforePrompt,
	})
	if err != nil {
		return ev, err
	}
	var p struct {
		Rollout     string `json:"transcript_path"`
		AgentID     string `json:"agent_id"`
		ToolUseID   string `json:"tool_use_id"`
		LastMessage string `json:"last_assistant_message"`
	}
	if json.Unmarshal(stdin, &p) != nil {
		return ev, nil
	}
	ev.ToolCallID, ev.SubagentID = p.ToolUseID, p.AgentID
	if p.Rollout == "" {
		return ev, nil
	}
	// A subagent writes its own rollout, named after its own thread.
	if ev.SubagentID == "" && !strings.Contains(filepath.Base(p.Rollout), ev.AgentSessionID) {
		ev.SubagentID = strings.TrimSuffix(filepath.Base(p.Rollout), ".jsonl")
	}
	switch want := strings.TrimSpace(p.LastMessage); {
	case ev.Trigger == TriggerTool && p.ToolUseID != "":
		ev.Written = func() bool {
			return slices.ContainsFunc(tailLines(p.Rollout), func(l string) bool { return strings.Contains(l, p.ToolUseID) })
		}
	case ev.Trigger == TriggerStop && want != "":
		ev.Written = func() bool { return codexAnswered(tailLines(p.Rollout), want) }
	}
	return ev, nil
}

// codexAnswered reports whether the current turn has the given last message.
func codexAnswered(lines []string, want string) bool {
	for i := len(lines) - 1; i >= 0; i-- {
		var e struct {
			Payload struct {
				Type, Role string
				Content    []struct{ Text string }
			}
		}
		if json.Unmarshal([]byte(lines[i]), &e) != nil {
			continue
		}
		if e.Payload.Type == "task_started" {
			return false
		}
		if e.Payload.Type != "message" || e.Payload.Role != "assistant" {
			continue
		}
		for _, c := range e.Payload.Content {
			if t := strings.TrimSpace(c.Text); t != "" && strings.HasSuffix(want, t) {
				return true
			}
		}
	}
	return false
}

// ResumeCommand passes -C so that Codex uses the restored directory instead of
// asking about, or returning to, the one recorded in the session.
func (codex) ResumeCommand(id string) []string {
	if !validSessionID(id) {
		return nil
	}
	return []string{"codex", "resume", "-C", ".", id}
}
