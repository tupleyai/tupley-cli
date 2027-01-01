package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

// BeforeTimeout is how long a save before a call or a prompt may hold up the agent.
// The agent's own limit for the hook is a little longer.
const BeforeTimeout = 25 * time.Second

// IsBefore reports whether a request asks for a save before something happens.
func (r Request) IsBefore() bool {
	return r.Trigger == TriggerBeforeCall || r.Trigger == TriggerBeforePrompt
}

// SaveBefore makes sure that the files are in a step before the agent changes them.
// Mostly they are, because every call is followed by a save; then nothing is stored.
// But somebody may have edited them since. The step is nil if there was no need.
func (a *App) SaveBefore(ctx context.Context, ws string, r Request) (*meta.Step, error) {
	unlock, err := lock(ctx, ws, true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// Calls that ended keep a step of their own.
	queued, err := takeQueue(ws)
	if err != nil {
		return nil, err
	}
	if len(queued) > 0 {
		if _, err := a.saveLocked(ctx, ws, queued); err != nil {
			return nil, err
		}
	}
	head, changed, err := a.changedSince(ctx, ws)
	if err != nil {
		return nil, err
	}
	var saved *meta.Step
	call, prompt := r.ToolCallID, r.Trigger == TriggerBeforePrompt
	if changed {
		r.note = map[string]string{TriggerBeforeCall: meta.NoteBeforeCall, TriggerBeforePrompt: meta.NoteBeforePrompt}[r.Trigger]
		r.Trigger, r.ToolCallID, r.SubagentID = "manual", "", ""
		step, err := a.saveLocked(ctx, ws, []Request{r})
		if err != nil {
			return nil, err
		}
		saved, head = &step, step.Step
	}
	if call != "" {
		rememberCall(ws, call, head)
	}
	if prompt && r.AgentSessionID != "" {
		if cfg, _, err := workspaceConfig(ws); err == nil && cfg.AlertsOn() {
			rememberTurn(ws, r.AgentSessionID, head)
		}
	}
	return saved, nil
}

// changedSince compares the workspace with the latest step. It needs the lock.
func (a *App) changedSince(ctx context.Context, ws string) (head int, changed bool, err error) {
	cfg, _, err := workspaceConfig(ws)
	if err != nil {
		return 0, false, err
	}
	t, err := a.target(config.Root{}, cfg)
	if err != nil {
		return 0, false, err
	}
	s, err := a.open(ctx, t, cfg.Session, cfg.Passphrase, "rw", "")
	if err != nil {
		return 0, false, err
	}
	state, err := config.LoadState(ws)
	if err != nil {
		return 0, false, err
	}
	known, ok := a.loadKnownHead(s)
	trusted := ok && known.Hash == state.Head && state.Pending == ""
	if !trusted {
		if known, err = a.readHead(ctx, s, state); err != nil {
			return 0, false, err
		}
	}
	if known.Step == nil {
		return 0, true, nil // nothing is saved yet
	}
	secrets, err := a.savesSecrets(t, cfg)
	if err != nil {
		return 0, false, err
	}
	eng, err := a.engine(ctx, s, engine.Config{ReadOnly: true, Trusted: trusted})
	if err != nil {
		return 0, false, err
	}
	defer eng.Close(context.WithoutCancel(ctx))
	files := known.Step.Snapshots[engine.WorkspaceSource]
	if same, err := eng.Unchanged(ctx, files, ws, engine.DefaultIgnores, known.Step.Secrets && secrets); err == nil && same {
		return known.Head.Step, false, nil
	}
	// Something is different, but maybe only a time.
	res, err := eng.Revert(ctx, files, ws, engine.RevertOptions{
		IgnoreRules: engine.DefaultIgnores, DryRun: true, Secrets: known.Step.Secrets, CurrentSecrets: secrets,
	})
	return known.Head.Step, err != nil || len(res.Changes) > 0, nil
}

// startedCall says which step was the latest when a call began.
type startedCall struct {
	ID   string `json:"id"`
	Step int    `json:"step"`
}

const maxStarted = 64

func startedFile(ws string) string { return filepath.Join(config.Dir(ws), "calls.json") }

func startedCalls(ws string) (list []startedCall) {
	b, err := os.ReadFile(startedFile(ws))
	if err != nil || json.Unmarshal(b, &list) != nil {
		return nil
	}
	return list
}

// rememberCall notes the start of a call. Failing to only makes undo less exact for
// calls that run at the same time.
func rememberCall(ws, id string, step int) {
	if len(id) > 256 {
		return
	}
	list := append(startedCalls(ws), startedCall{id, step})
	if b, err := json.Marshal(list[max(0, len(list)-maxStarted):]); err == nil {
		_ = replaceFile(startedFile(ws), b)
	}
}

// callFrom finds the step before which the first of some calls began, or 0.
func callFrom(ws string, reqs []Request) (from int) {
	list := startedCalls(ws)
	for _, r := range reqs {
		for _, c := range list {
			if r.Trigger == "tool" && r.ToolCallID != "" && c.ID == r.ToolCallID && (from == 0 || c.Step < from) {
				from = c.Step
			}
		}
	}
	return from
}
