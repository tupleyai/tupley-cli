// Package convo finds the conversation that belongs to a step.
//
// A step made by a tool call is saved while the agent waits for its hook. The
// files are as the call left them, but the transcript does not have the result of
// the call yet: the agent writes it when the hook is done. The steps after it do.
// Transcripts only grow, so a later one, cut after that result, is the
// conversation at the step. Nothing has to be saved twice and no step record ever
// changes.
package convo

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/tupleyai/tupley-cli/internal/agent"
	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

// FinalSource is a second snapshot of the agent state in step 1 of a fork: that
// of the step after the one that was forked.
const FinalSource = "agent-state-final"

// How far At looks ahead. The result is normally in the next step.
const (
	maxTried   = 8
	maxScanned = 50
)

// Files reads snapshots. Paths use slashes and start with the name of a part.
type Files interface {
	SnapshotDir(ctx context.Context, snapshotID, dir string) ([]engine.DirItem, error)
	SnapshotFile(ctx context.Context, snapshotID, file string) ([]byte, error)
}

// Steps reads step records; *meta.Repo does.
type Steps interface {
	Step(ctx context.Context, n int) (meta.Step, error)
}

// File is one file of the agent state.
type File struct {
	Part string // name of the StatePath
	Rel  string // slash path below it; "" if the StatePath is a file
	Data []byte
}

// Conversation is a transcript as it was at a step.
type Conversation struct {
	Transcript File
	// Extra are files the transcript refers to and the step itself does not have.
	Extra []File
	// Complete is false if the result of the step's own tool call is missing. Why
	// then says so in words.
	Complete bool
	Why      string
	// Final is the snapshot of a later step the end was taken from, or "".
	Final string
	// Calls are the tool calls whose results end the transcript, if known.
	Calls []string
}

// ErrNone means that the step has no transcript, or one of an agent whose
// transcripts are not understood.
var ErrNone = errors.New("no conversation to go back to")

// At returns the conversation of a step: with the result of its tool call and
// nothing after it. Head is the latest step of the session.
func At(ctx context.Context, steps Steps, files Files, step meta.Step, head int) (Conversation, error) {
	own, err := find(ctx, files, step.Snapshots[engine.StateSource], step)
	if err != nil {
		return Conversation{}, err
	}
	if len(own) == 0 {
		return Conversation{}, ErrNone
	}
	c := Conversation{Transcript: own[len(own)-1], Complete: true}
	if step.Trigger == "stop" || step.Trigger != "tool" && len(step.ToolCallIDs) == 0 && step.SubagentID == "" {
		return c, nil // the agent was not waiting for a result
	}
	c.Complete = false
	calls := step.ToolCallIDs
	if len(calls) == 0 {
		if step.SubagentID != "" {
			c.Why = "the call was made inside a subagent, so the main conversation stops before the subagent's answer"
			return c, nil
		}
		calls = agent.Unanswered(step.Agent, c.Transcript.Data) // saved by v0.1
	}
	c.Calls = calls
	c.Why = "the agent stopped before the result of the last call was saved"

	for _, f := range own {
		data, err := agent.CutAfter(step.Agent, f.Data, calls)
		if err == nil {
			if step.Trigger == "tool" {
				f.Data = data
			}
			return Conversation{Transcript: f, Complete: true, Calls: calls}, nil
		}
	}
	try := func(id string) (done bool, err error) {
		later, err := find(ctx, files, id, step)
		if err != nil {
			return false, err
		}
		for _, f := range later {
			data, err := agent.CutAfter(step.Agent, f.Data, calls)
			if errors.Is(err, agent.ErrSharedResult) {
				c.Why = "the agent ran the call in one script with later calls and got one result for all of them"
				return true, nil
			}
			if err != nil {
				continue
			}
			f.Data = data
			c = Conversation{Transcript: f, Complete: true, Final: id, Calls: calls}
			c.Extra, err = extra(ctx, files, step, id, f)
			return true, err
		}
		return false, nil
	}
	if id := step.Snapshots[FinalSource]; id != "" {
		if done, err := try(id); done || err != nil {
			return c, err
		}
	}
	if step.Step == 1 && step.Snapshots[FinalSource] != "" {
		return c, nil // the later steps of a fork belong to another branch
	}
	for n, tried := step.Step+1, 0; n <= min(head, step.Step+maxScanned) && tried < maxTried; n++ {
		s, err := steps.Step(ctx, n)
		if err != nil {
			return c, err
		}
		id := s.Snapshots[engine.StateSource]
		if s.Agent != step.Agent || id == "" {
			continue
		}
		tried++
		if done, err := try(id); done || err != nil {
			return c, err
		}
	}
	return c, nil
}

// Before returns the conversation as it was when the agent was about to make the
// tool call of the step.
func Before(ctx context.Context, files Files, step meta.Step) (Conversation, error) {
	own, err := find(ctx, files, step.Snapshots[engine.StateSource], step)
	if err != nil {
		return Conversation{}, err
	}
	calls := step.ToolCallIDs
	if len(calls) == 0 && step.Trigger == "tool" && step.SubagentID == "" && len(own) > 0 {
		calls = agent.Unanswered(step.Agent, own[len(own)-1].Data)
	}
	for _, f := range own {
		if data, ok := agent.CutBefore(step.Agent, f.Data, calls); ok {
			f.Data = data
			return Conversation{Transcript: f, Complete: true}, nil
		}
	}
	return Conversation{}, ErrNone
}

// find returns the transcripts of the step's conversation in a snapshot. There is
// more than one only if Codex started a new file for it; the newest is last.
func find(ctx context.Context, files Files, id string, step meta.Step) ([]File, error) {
	if id == "" || step.AgentSessionID == "" || !agent.CanCut(step.Agent) {
		return nil, nil
	}
	parts, err := files.SnapshotDir(ctx, id, "")
	if err != nil {
		return nil, err
	}
	var out []File
	add := func(part, rel string) error {
		data, err := files.SnapshotFile(ctx, id, path.Join(part, rel))
		out = append(out, File{part, rel, data})
		return err
	}
	for _, p := range parts {
		if !p.Dir {
			if agent.IsTranscript(step.Agent, step.AgentSessionID, p.Name, "") {
				if err := add(p.Name, ""); err != nil {
					return nil, err
				}
			}
			continue
		}
		if !agent.IsTranscript(step.Agent, step.AgentSessionID, p.Name, step.AgentSessionID+".jsonl") {
			continue
		}
		items, err := files.SnapshotDir(ctx, id, p.Name)
		if err != nil {
			return nil, err
		}
		for _, i := range items {
			if !i.Dir && agent.IsTranscript(step.Agent, step.AgentSessionID, p.Name, i.Name) {
				if err := add(p.Name, i.Name); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

// extra returns the tool results that the end of the transcript refers to and
// that were stored after the step.
func extra(ctx context.Context, files Files, step meta.Step, later string, t File) ([]File, error) {
	dir := agent.ToolResultDir(step.Agent, step.AgentSessionID)
	if dir == "" || t.Rel == "" {
		return nil, nil
	}
	list := func(id string) (map[string]bool, error) {
		out := map[string]bool{}
		items, err := files.SnapshotDir(ctx, id, path.Join(t.Part, dir))
		if errors.Is(err, engine.ErrNotInSnapshot) {
			return out, nil
		}
		for _, i := range items {
			if !i.Dir {
				out[i.Name] = true
			}
		}
		return out, err
	}
	had, err := list(step.Snapshots[engine.StateSource])
	if err != nil {
		return nil, err
	}
	now, err := list(later)
	if err != nil {
		return nil, err
	}
	var out []File
	text := string(t.Data)
	for name := range now {
		if had[name] || !strings.Contains(text, name) {
			continue
		}
		rel := path.Join(dir, name)
		data, err := files.SnapshotFile(ctx, later, path.Join(t.Part, rel))
		if err != nil {
			return nil, fmt.Errorf("tool result %s: %w", name, err)
		}
		out = append(out, File{t.Part, rel, data})
	}
	return out, nil
}
