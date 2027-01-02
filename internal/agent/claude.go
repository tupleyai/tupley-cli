package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

type claudeCode struct{}

const (
	claudeProjects    = "claude-projects"
	claudeSub         = "claude-projects.sub"
	claudeFileHistory = "claude-file-history."
	claudeTasks       = "claude-tasks."
	claudeKeyMax      = 200
)

var (
	claudeEvents = []hookEvent{
		{"PreToolUse", "^(?!(" + strings.Join(readOnlyTools, "|") + ")$)", beforeTimeout},
		{"PostToolUse", "", hookTimeout}, {"PostToolUseFailure", "", hookTimeout},
		{"UserPromptSubmit", "", beforeTimeout}, {"Stop", "", hookTimeout},
	}
	// Below a workspace the key continues with "-" for the path separator.
	claudeSubPattern     = regexp.MustCompile(`^-[A-Za-z0-9-]+$`)
	claudeProjectDirName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

func (claudeCode) Name() string { return "claude-code" }

func claudeHome(home string) string {
	return envDir("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
}

// claudeKey turns an absolute, NFC-normalised path into the directory name
// Claude Code uses under projects/. JavaScript strings are UTF-16, so a
// character outside the BMP becomes two dashes.
func claudeKey(path string) string {
	units := utf16.Encode([]rune(path))
	key := make([]byte, len(units))
	var hash int32
	for i, u := range units {
		hash = hash*31 + int32(u)
		if u < 128 && (u >= 'a' && u <= 'z' || u >= 'A' && u <= 'Z' || u >= '0' && u <= '9') {
			key[i] = byte(u)
		} else {
			key[i] = '-'
		}
	}
	if len(key) <= claudeKeyMax {
		return string(key)
	}
	abs := int64(hash)
	if abs < 0 {
		abs = -abs
	}
	return string(key[:claudeKeyMax]) + "-" + strconv.FormatInt(abs, 36)
}

// claudeProjectName returns the projects/ entry for a workspace. fixed is true
// when the user chose the name, so it does not follow the path.
func claudeProjectName(workspace string) (name string, fixed bool, err error) {
	if n := os.Getenv("CLAUDE_CODE_PROJECT_DIR_NAME"); os.Getenv("CLAUDE_CONFIG_DIR") != "" && claudeProjectDirName.MatchString(n) {
		return n, true, nil
	}
	ws := realPath(workspace)
	if mayNeedNFC(ws) {
		return "", false, fmt.Errorf("%w: claude-code: %q contains decomposed Unicode characters; rename the directory", ErrUnsupportedWorkspace, ws)
	}
	return claudeKey(ws), false, nil
}

func (claudeCode) usedHere(workspace, home string) bool {
	if isDir(filepath.Join(workspace, ".claude")) {
		return true
	}
	name, _, err := claudeProjectName(workspace)
	return err == nil && isDir(filepath.Join(claudeHome(home), "projects", name))
}

func (c claudeCode) Detect(workspace, home string) bool {
	return c.usedHere(workspace, home) || isDir(claudeHome(home))
}

func (claudeCode) StatePaths(workspace, home string) []StatePath {
	name, fixed, err := claudeProjectName(workspace)
	if err != nil {
		return nil // InstallHooks reports this error
	}
	root := claudeHome(home)
	projects := filepath.Join(root, "projects")
	out := []StatePath{{claudeProjects, filepath.Join(projects, name), true}}
	dirs := []string{out[0].Path}

	// Sessions started in a subdirectory have their own project directory. The
	// name alone is ambiguous (/w-x and /w/x match), so check the cwd inside.
	if !fixed && len(name) <= claudeKeyMax {
		ws := realPath(workspace)
		entries, _ := os.ReadDir(projects)
		for _, e := range entries {
			suffix, ok := strings.CutPrefix(e.Name(), name)
			if !ok || !e.IsDir() || !claudeSubPattern.MatchString(suffix) || len(e.Name()) > claudeKeyMax {
				continue
			}
			dir := filepath.Join(projects, e.Name())
			cwd := claudeDirCwd(dir, e.Name())
			// Restored transcripts still name the old machine's path. Then an
			// existing subdirectory with this key decides.
			if cwd != "" && within(ws, cwd) || cwd == "" && claudeHasSubdir(ws, e.Name()) {
				out = append(out, StatePath{claudeSub + suffix, dir, true})
				dirs = append(dirs, dir)
			}
		}
	}

	// File history and task lists are global directories keyed by session ID.
	// Take only the entries that belong to this workspace's sessions.
	seen := map[string]bool{}
	for _, d := range dirs {
		for _, id := range claudeSessionIDs(d) {
			if seen[id] {
				continue
			}
			seen[id] = true
			for _, s := range []struct{ prefix, dir string }{{claudeFileHistory, "file-history"}, {claudeTasks, "tasks"}} {
				if p := filepath.Join(root, s.dir, id); isDir(p) {
					out = append(out, StatePath{s.prefix + id, p, true})
				}
			}
		}
	}
	return out
}

func claudeSessionIDs(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var ids []string
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".jsonl"); ok && !e.IsDir() && validSessionID(id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// claudeDirCwd returns the working directory recorded in a project directory,
// provided it really derives that directory's name.
func claudeDirCwd(dir, name string) string {
	for _, id := range claudeSessionIDs(dir) {
		f, err := os.Open(filepath.Join(dir, id+".jsonl"))
		if err != nil {
			continue
		}
		cwd := ""
		r := bufio.NewReader(io.LimitReader(f, 8<<20))
		for i := 0; i < 200 && cwd == ""; i++ {
			line, err := r.ReadBytes('\n')
			var e struct {
				Cwd string `json:"cwd"`
			}
			if json.Unmarshal(line, &e) == nil && e.Cwd != "" && claudeKey(e.Cwd) == name {
				cwd = e.Cwd
			}
			if err != nil {
				break
			}
		}
		f.Close()
		if cwd != "" {
			return cwd
		}
	}
	return ""
}

// claudeHasSubdir reports whether some directory below dir has the given key.
// It only descends into directories whose key is a prefix of it.
func claudeHasSubdir(dir, key string) bool {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if k := claudeKey(p); k == key || strings.HasPrefix(key, k+"-") && claudeHasSubdir(p, key) {
			return true
		}
	}
	return false
}

func (claudeCode) RestoreTargets(saved []StatePath, workspace, home string) map[string]string {
	out := map[string]string{}
	root := claudeHome(home)
	name, fixed, err := claudeProjectName(workspace)
	for _, s := range saved {
		if suffix, ok := strings.CutPrefix(s.Name, claudeSub); ok {
			// Past 200 characters the name is hashed from the real path, which
			// the saved suffix does not contain.
			if err == nil && !fixed && claudeSubPattern.MatchString(suffix) && len(name)+len(suffix) <= claudeKeyMax {
				out[s.Name] = filepath.Join(root, "projects", name+suffix)
			}
		} else if id, ok := strings.CutPrefix(s.Name, claudeFileHistory); ok && validSessionID(id) {
			out[s.Name] = filepath.Join(root, "file-history", id)
		} else if id, ok := strings.CutPrefix(s.Name, claudeTasks); ok && validSessionID(id) {
			out[s.Name] = filepath.Join(root, "tasks", id)
		} else if s.Name == claudeProjects && err == nil {
			out[s.Name] = filepath.Join(root, "projects", name)
		}
	}
	return out
}

// The hook goes into settings.local.json: it applies to this project only and
// holds a machine-specific binary path that should not be committed.
func claudeSettings(workspace string) string {
	return filepath.Join(workspace, ".claude", "settings.local.json")
}

func (claudeCode) InstallHooks(workspace, home, tupleyBin string) error {
	if _, _, err := claudeProjectName(workspace); err != nil {
		return err
	}
	spec, err := newHookSpec("claude-code", tupleyBin)
	if err != nil {
		return err
	}
	return editHookFile(claudeSettings(workspace), claudeEvents, spec)
}

func (claudeCode) UninstallHooks(workspace, home string) error {
	return editHookFile(claudeSettings(workspace), nil, nil)
}

func (claudeCode) ParseHook(stdin []byte) (HookEvent, error) {
	ev, err := parseCommandHook("claude-code", stdin, map[string]string{
		"PostToolUse": TriggerTool, "PostToolUseFailure": TriggerTool, "Stop": TriggerStop,
		"PreToolUse": TriggerBeforeCall, "UserPromptSubmit": TriggerBeforePrompt,
	})
	if err != nil {
		return ev, err
	}
	// The transcript is written asynchronously. Know what to look for in it. A
	// subagent has its own transcript, which the payload does not name.
	var p struct {
		Transcript  string `json:"transcript_path"`
		AgentID     string `json:"agent_id"`
		ToolUseID   string `json:"tool_use_id"`
		LastMessage string `json:"last_assistant_message"`
	}
	if json.Unmarshal(stdin, &p) != nil {
		return ev, nil
	}
	ev.ToolCallID, ev.SubagentID = p.ToolUseID, p.AgentID
	if p.Transcript == "" || p.AgentID != "" {
		return ev, nil
	}
	switch {
	case ev.Trigger == TriggerTool && p.ToolUseID != "":
		ev.Written = func() bool {
			return claudeTranscriptHas(p.Transcript, func(kind, text string) bool { return kind == "tool_use" && text == p.ToolUseID })
		}
	case ev.Trigger == TriggerStop && strings.TrimSpace(p.LastMessage) != "":
		want := strings.TrimSpace(p.LastMessage)
		ev.Written = func() bool {
			return claudeTranscriptHas(p.Transcript, func(kind, text string) bool {
				text = strings.TrimSpace(text)
				return kind == "text" && text != "" && strings.HasSuffix(want, text)
			})
		}
	}
	return ev, nil
}

// claudeTranscriptHas looks for a block of the last assistant messages. For a
// tool call match gets its ID, for text the text.
func claudeTranscriptHas(path string, match func(kind, text string) bool) bool {
	lines := tailLines(path)
	// The text after a prompt is the answer to it; older text does not count.
	for i := len(lines) - 1; i >= 0; i-- {
		var e struct {
			Type    string `json:"type"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(lines[i]), &e) != nil {
			continue
		}
		var blocks []struct{ Type, Text, ID string }
		_ = json.Unmarshal(e.Message.Content, &blocks)
		if e.Type == "assistant" {
			for _, c := range blocks {
				if match(c.Type, c.Text+c.ID) {
					return true
				}
			}
		} else if e.Type == "user" && !slices.ContainsFunc(blocks, func(c struct{ Type, Text, ID string }) bool { return c.Type == "tool_result" }) {
			return false
		}
	}
	return false
}

func (claudeCode) ResumeCommand(id string) []string {
	if !validSessionID(id) {
		return nil
	}
	return []string{"claude", "--resume", id}
}
