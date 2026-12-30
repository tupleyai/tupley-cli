// Package agent knows, for each supported coding agent, which files hold the
// session state, how to install the checkpoint hook, how to read the hook
// payload, where state goes on restore and how to resume. Every fact used here
// is listed with its source in SOURCES.md.
package agent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// StatePath is one piece of agent state to capture. Path may be a directory or
// a single file, and may not exist yet when Optional is set.
type StatePath struct {
	Name     string // stable key, safe to use as a file name
	Path     string // absolute path on this machine
	Optional bool
}

// Adapter describes one coding agent.
type Adapter interface {
	Name() string
	// Detect reports whether the agent has been used with this workspace, or
	// is at least set up under home.
	Detect(workspace, home string) bool
	// StatePaths lists what to capture besides the workspace. It must be
	// called again for every save, because sessions come and go. It never
	// returns credential files or whole config directories.
	StatePaths(workspace, home string) []StatePath
	// RestoreTargets maps the name of each saved StatePath to its place on
	// this machine. A name that cannot be placed is left out; CheckRestore
	// turns that into an error for the user.
	RestoreTargets(saved []StatePath, workspace, home string) map[string]string
	InstallHooks(workspace, home, tupleyBin string) error
	UninstallHooks(workspace, home string) error
	ParseHook(stdin []byte) (HookEvent, error)
	// ResumeCommand returns the argv that resumes the session. It must be run
	// from the root of the restored workspace. It returns nil for an ID that
	// is not a plausible session ID.
	ResumeCommand(agentSessionID string) []string
}

// HookEvent is the agent-independent form of a hook payload.
type HookEvent struct {
	AgentSessionID string
	Trigger        string // one of the Trigger constants
	ToolName       string
	Cwd            string
	ToolCallID     string // as the transcript names the call; may be empty
	SubagentID     string // set when the call was made inside a subagent
	// Written reports whether the agent has written the part of the
	// conversation that this event is about. Nil when that cannot be told.
	Written func() bool
}

const (
	TriggerTool = "tool"
	TriggerStop = "stop"
	// The agent is about to make a call, or to work on a prompt.
	TriggerBeforeCall   = "before-call"
	TriggerBeforePrompt = "before-prompt"
)

var (
	// ErrNotRestorable: some saved state has no valid place on this machine.
	ErrNotRestorable = errors.New("agent state cannot be placed on this machine")
	// ErrUnsupportedWorkspace: the agent's storage key cannot be derived
	// reliably for this workspace path.
	ErrUnsupportedWorkspace = errors.New("workspace path not supported for this agent")
	// ErrUnsupportedEvent: the payload is valid but not an event we save on.
	ErrUnsupportedEvent = errors.New("unsupported hook event")
)

// All returns every adapter, in a fixed order.
func All() []Adapter { return []Adapter{claudeCode{}, codex{}, openCode{}} }

// Get returns the adapter with the given name.
func Get(name string) (Adapter, bool) {
	for _, a := range All() {
		if a.Name() == name {
			return a, true
		}
	}
	return nil, false
}

// DetectAll returns the agents used with this workspace. If none has left a
// trace there, it returns the agents that are set up under home.
func DetectAll(workspace, home string) []Adapter {
	var here, installed []Adapter
	for _, a := range All() {
		if a.(interface{ usedHere(ws, home string) bool }).usedHere(workspace, home) {
			here = append(here, a)
		} else if a.Detect(workspace, home) {
			installed = append(installed, a)
		}
	}
	if len(here) > 0 {
		return here
	}
	return installed
}

// HookFile returns the file that InstallHooks writes in the workspace.
func HookFile(a Adapter, workspace string) string {
	switch a.(type) {
	case claudeCode:
		return claudeSettings(workspace)
	case codex:
		return codexHooks(workspace)
	case openCode:
		return openCodePluginPath(workspace)
	}
	return ""
}

// CheckRestore reports saved state that RestoreTargets cannot place. The error
// wraps ErrNotRestorable and names the entries.
func CheckRestore(a Adapter, saved []StatePath, workspace, home string) error {
	targets := a.RestoreTargets(saved, workspace, home)
	var missing []string
	for _, s := range saved {
		if _, ok := targets[s.Name]; !ok {
			missing = append(missing, s.Name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return fmt.Errorf("%w: %s, workspace %q, entries %s; restore to the original workspace path instead",
		ErrNotRestorable, a.Name(), workspace, strings.Join(missing, ", "))
}

// IsCredentialFile reports whether a base name is known to hold secrets or
// account details for one of the agents. Callers can use it as a last filter
// when walking a StatePath.
func IsCredentialFile(name string) bool {
	switch n := strings.ToLower(filepath.Base(name)); n {
	case ".credentials.json", // Claude Code login
		".claude.json", // Claude Code account details, MCP server env
		"mcp-needs-auth-cache.json",
		"auth.json",     // Codex, and OpenCode 1.x
		"mcp-auth.json", // OpenCode 1.x MCP tokens
		"credentials.json",
		"account.json":
		return true
	default:
		// OpenCode keeps provider keys and account tokens in its database.
		return strings.HasPrefix(n, "opencode") && strings.Contains(n, ".db")
	}
}

// Session IDs become file names and command arguments, so keep them strict.
var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func validSessionID(id string) bool { return sessionIDPattern.MatchString(id) }

// realPath makes p absolute and resolves symlinks. Parts that do not exist yet
// are kept as written below the nearest existing parent.
func realPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	rest := ""
	for dir := abs; ; {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return abs
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}

// within reports whether p is root or inside it. Both must be real paths.
func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// tailLines returns the last lines of a transcript, nil if it cannot be read. The
// first one may be cut off.
func tailLines(path string) []string {
	const tail = 4 << 20
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > tail {
		if _, err := f.Seek(-tail, io.SeekEnd); err != nil {
			return nil
		}
	}
	b, err := io.ReadAll(io.LimitReader(f, 2*tail))
	if err != nil {
		return nil
	}
	return strings.Split(string(b), "\n")
}

// envDir returns the directory named by an environment variable, or fallback.
func envDir(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		if abs, err := filepath.Abs(v); err == nil {
			return abs
		}
	}
	return fallback
}

// mayNeedNFC reports whether p could change under Unicode NFC normalisation.
// The standard library cannot normalise, so such paths are refused.
func mayNeedNFC(p string) bool {
	for _, r := range p {
		if unicode.Is(unicode.M, r) || (r >= 0x1100 && r <= 0x11FF) || (r >= 0xF900 && r <= 0xFAFF) ||
			(r >= 0x2F800 && r <= 0x2FA1F) || r == 0x2126 || r == 0x212A || r == 0x212B {
			return true
		}
	}
	return false
}
