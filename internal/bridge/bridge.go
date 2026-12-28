// Package bridge connects the agent adapters (internal/agent, standard library
// only) to the interface the commands use (app.AgentAdapter).
package bridge

import (
	"errors"
	"fmt"
	"os/exec"

	"github.com/tupleyai/tupley-cli/internal/agent"
	"github.com/tupleyai/tupley-cli/internal/app"
)

// All returns every supported agent, in detection order.
func All() []app.AgentAdapter {
	var out []app.AgentAdapter
	for _, a := range agent.All() {
		out = append(out, adapter{a})
	}
	return out
}

type adapter struct{ a agent.Adapter }

func (b adapter) Name() string { return b.a.Name() }

// Detect prefers agents that left a trace in the workspace over agents that are
// only installed on this machine.
func (b adapter) Detect(workspace, home string) bool {
	for _, d := range agent.DetectAll(workspace, home) {
		if d.Name() == b.a.Name() {
			return true
		}
	}
	return false
}

// Installed implements app.HookFinder. OpenCode is left out: its adapter has not
// been run with the real program, so it is only used when asked for or detected.
func (b adapter) Installed(workspace, home string) bool {
	program := map[string]string{"claude-code": "claude", "codex": "codex"}[b.a.Name()]
	if program == "" {
		return false
	}
	if b.a.Detect(workspace, home) {
		return true
	}
	_, err := exec.LookPath(program) // installed, but never started
	return err == nil
}

func (b adapter) StatePaths(workspace, home string) []app.StatePath {
	var out []app.StatePath
	for _, p := range b.a.StatePaths(workspace, home) {
		out = append(out, app.StatePath(p))
	}
	return out
}

func (b adapter) RestoreTargets(saved []app.StatePath, workspace, home string) (map[string]string, error) {
	var in []agent.StatePath
	for _, p := range saved {
		in = append(in, agent.StatePath(p))
	}
	if err := agent.CheckRestore(b.a, in, workspace, home); err != nil {
		return nil, err
	}
	return b.a.RestoreTargets(in, workspace, home), nil
}

func (b adapter) ExcludeFile(name string) bool { return agent.IsCredentialFile(name) }

func (b adapter) HookFile(workspace string) string { return agent.HookFile(b.a, workspace) }

func (b adapter) InstallHooks(workspace, home, tupleyBin string) (string, error) {
	if err := b.a.InstallHooks(workspace, home, tupleyBin); err != nil {
		return "", err
	}
	if b.a.Name() == "codex" {
		return agent.CodexTrustNotice(workspace), nil
	}
	return "", nil
}

func (b adapter) UninstallHooks(workspace, home string) error {
	return b.a.UninstallHooks(workspace, home)
}

func (b adapter) ParseHook(stdin []byte) (app.HookEvent, error) {
	ev, err := b.a.ParseHook(stdin)
	if errors.Is(err, agent.ErrUnsupportedEvent) {
		err = fmt.Errorf("%w: %w", app.ErrIgnoreEvent, err)
	}
	return app.HookEvent{
		AgentSessionID: ev.AgentSessionID, Trigger: ev.Trigger, ToolName: ev.ToolName, Cwd: ev.Cwd, Written: ev.Written,
		ToolCallID: ev.ToolCallID, SubagentID: ev.SubagentID,
	}, err
}

func (b adapter) ResumeCommand(id string) []string { return b.a.ResumeCommand(id) }
