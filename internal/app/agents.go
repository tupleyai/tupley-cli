package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// This file is the seam for agent support. The CLI knows agents only through
// AgentAdapter; adapters are passed in when the App is built (cmd/tupley/main.go).

// StatePath is a directory or file that an agent keeps outside the workspace (or
// inside <workspace>/.tupley, which the workspace snapshot never includes).
type StatePath struct {
	Name     string // stable key, e.g. "claude-projects"; letters, digits, '.', '_', '-'
	Path     string // absolute path on this machine
	Optional bool   // skip silently when it does not exist
}

// HookEvent is what the CLI needs to know about one hook call.
type HookEvent struct {
	AgentSessionID string
	Trigger        string // "tool", "stop", or one of the two below
	ToolName       string
	Cwd            string
	ToolCallID     string // as the agent's transcript names the call
	SubagentID     string // set when a subagent made the call
	// Written reports whether the agent has written the part of the
	// conversation that this event is about. Nil when that cannot be told.
	Written func() bool
}

// Triggers of a HookEvent for a save before something happens. No step has them;
// see SaveBefore.
const (
	TriggerBeforeCall   = "before-call"
	TriggerBeforePrompt = "before-prompt"
)

// ErrIgnoreEvent is returned by ParseHook for a valid payload that is not a
// reason to save. The hook call then ends successfully without a save.
var ErrIgnoreEvent = errors.New("hook event does not need a checkpoint")

// AgentAdapter describes one coding agent.
type AgentAdapter interface {
	Name() string
	// Detect reports whether the agent is in use here. Used by init.
	Detect(workspace, home string) bool
	// StatePaths lists what to save besides the workspace. Called on every save.
	StatePaths(workspace, home string) []StatePath
	// RestoreTargets says where each saved path belongs on this machine. Every
	// entry of saved must be in the result; otherwise return an error.
	RestoreTargets(saved []StatePath, workspace, home string) (map[string]string, error)
	// ExcludeFile reports whether a file inside a state path must never be saved,
	// judged by its base name (for example a credentials file).
	ExcludeFile(name string) bool
	// HookFile is the file that InstallHooks changes, or "".
	HookFile(workspace string) string
	// InstallHooks makes the agent run `tupleyBin save --hook` after tool calls.
	// It is idempotent. The notice, if any, is shown to the user.
	InstallHooks(workspace, home, tupleyBin string) (notice string, err error)
	UninstallHooks(workspace, home string) error
	// ParseHook reads the payload that `tupley save --hook` got on stdin.
	ParseHook(stdin []byte) (HookEvent, error)
	// ResumeCommand returns the argv that resumes the conversation when run in the
	// workspace root, or nil.
	ResumeCommand(agentSessionID string) []string
}

// HookFinder is implemented by adapters whose hook `tupley init` installs whenever
// the agent is on this machine, next to that of the detected agent.
type HookFinder interface {
	Installed(workspace, home string) bool
}

// GenericAgent is the name of the built-in adapter.
const GenericAgent = "generic"

// ErrNoHooks is returned by the generic adapter for hook commands.
var ErrNoHooks = errors.New(`the "generic" agent has no hooks; call "tupley save --hook" from your own tooling`)

// Generic saves the workspace and the configured state paths, and knows nothing
// about any agent.
type Generic struct{}

func (Generic) Name() string                                { return GenericAgent }
func (Generic) Detect(_, _ string) bool                     { return false }
func (Generic) StatePaths(_, _ string) []StatePath          { return nil }
func (Generic) ExcludeFile(string) bool                     { return false }
func (Generic) HookFile(string) string                      { return "" }
func (Generic) InstallHooks(_, _, _ string) (string, error) { return "", ErrNoHooks }
func (Generic) UninstallHooks(_, _ string) error            { return ErrNoHooks }
func (Generic) ResumeCommand(string) []string               { return nil }
func (Generic) RestoreTargets(saved []StatePath, _, _ string) (map[string]string, error) {
	if len(saved) > 0 {
		return nil, fmt.Errorf("the generic agent has no state paths, but the checkpoint has %q", saved[0].Name)
	}
	return nil, nil
}

// ParseHook accepts empty input or {"trigger","toolName","agentSessionId","cwd"},
// all optional.
func (Generic) ParseHook(stdin []byte) (HookEvent, error) {
	ev := HookEvent{Trigger: "tool"}
	if strings.TrimSpace(string(stdin)) == "" {
		return ev, nil
	}
	var in struct{ Trigger, ToolName, AgentSessionID, Cwd string }
	if err := json.Unmarshal(stdin, &in); err != nil {
		return ev, fmt.Errorf("hook payload is not JSON: %w", err)
	}
	ev.ToolName, ev.AgentSessionID, ev.Cwd = in.ToolName, in.AgentSessionID, in.Cwd
	if in.Trigger != "" {
		ev.Trigger = in.Trigger
	}
	return ev, nil
}
