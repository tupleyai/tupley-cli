package app

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/tupleyai/tupley-cli/internal/workspace"
)

// HookAgentEnv is set in the hook command and names the agent that runs it, since
// a workspace can have the hooks of several.
const HookAgentEnv = "TUPLEY_HOOK_AGENT"

// CheckReady reports whether the workspace belongs to a session.
func (a *App) CheckReady(ws string) error {
	_, ok, err := workspaceConfig(ws)
	if err == nil && !ok {
		err = fmt.Errorf("%s is not set up: run `tupley init`", ws)
	}
	return err
}

// How long a hook waits for the agent to finish writing its transcript. After a
// tool call the wait is short because it holds up the agent, and the next save
// has the rest anyway. Nothing comes after a stop.
const (
	waitTool = 300 * time.Millisecond
	waitStop = 2 * time.Second
)

func waitWritten(ev HookEvent) {
	if ev.Written == nil {
		return
	}
	limit := waitTool
	if ev.Trigger == "stop" {
		limit = waitStop
	}
	for deadline := time.Now().Add(limit); !ev.Written() && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
}

// HookRequest turns a hook payload into a save request and finds the workspace
// it is for. Unless fixed, the workspace may also come from the payload or from
// Claude Code's CLAUDE_PROJECT_DIR, for agents that run hooks in another
// directory, such as the one the last shell command changed to.
func (a *App) HookRequest(ws string, fixed bool, payload []byte, req Request) (string, Request, error) {
	if dir := os.Getenv("CLAUDE_PROJECT_DIR"); !fixed && filepath.IsAbs(dir) {
		if other := workspace.Find(dir, a.Home); other != ws && a.CheckReady(other) == nil {
			return a.HookRequest(other, true, payload, req)
		}
	}
	cfg, ok, err := workspaceConfig(ws)
	if err != nil {
		return ws, req, err
	}
	name := cfg.Agent
	if n := cmp.Or(a.HookAgent, os.Getenv(HookAgentEnv)); n != "" {
		name = n
	}
	agent, err := a.agent(name)
	if err != nil {
		return ws, req, err
	}
	var ev HookEvent
	if ok {
		if ev, err = agent.ParseHook(payload); err != nil {
			return ws, req, err
		}
	} else if !fixed {
		// Only the payload can tell; read just the directory from it.
		if ev, err = (Generic{}).ParseHook(payload); err == nil && ev.Cwd != "" {
			if other := workspace.Find(ev.Cwd, a.Home); other != ws {
				return a.HookRequest(other, true, payload, req)
			}
		}
	}
	if !ok {
		return ws, req, a.CheckReady(ws)
	}
	waitWritten(ev)
	req.Agent, req.Trigger, req.AgentSessionID = agent.Name(), ev.Trigger, ev.AgentSessionID
	req.ToolCallID, req.SubagentID = ev.ToolCallID, ev.SubagentID
	if ev.ToolName != "" {
		req.ToolName = ev.ToolName
	}
	return ws, req, nil
}
