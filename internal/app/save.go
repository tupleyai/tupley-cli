package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
	"github.com/tupleyai/tupley-cli/internal/workspace"
)

const maxListed = 200

// Save saves now, waiting for a running save first. Requests waiting in the
// queue are covered by the same step.
func (a *App) Save(ctx context.Context, ws string, r Request) (meta.Step, error) {
	unlock, err := lock(ctx, ws, true)
	if err != nil {
		return meta.Step{}, err
	}
	defer unlock()
	queued, err := takeQueue(ws)
	if err != nil {
		return meta.Step{}, err
	}
	return a.saveLocked(ctx, ws, append(queued, r))
}

// Drain saves until the queue is empty. If another process holds the lock it
// returns at once: that process will see the queue when it is done.
func (a *App) Drain(ctx context.Context, ws string) ([]meta.Step, error) {
	var steps []meta.Step
	for !queueEmpty(ws) {
		unlock, err := lock(ctx, ws, false)
		if errors.Is(err, errLocked) {
			return steps, nil
		}
		if err != nil {
			return steps, err
		}
		reqs, err := takeQueue(ws)
		if err == nil && len(reqs) > 0 {
			var s meta.Step
			if s, err = a.saveLocked(ctx, ws, reqs); err == nil {
				steps = append(steps, s)
			}
		}
		unlock()
		if err != nil {
			return steps, err
		}
		// Check again after unlocking: a request may have arrived while its
		// sender could not get the lock.
	}
	return steps, nil
}

// saveLocked first tries to save on top of the head this machine remembers,
// without reading anything from the storage. If that fails for any reason that
// may be the memory's fault, it forgets everything and starts from the storage.
func (a *App) saveLocked(ctx context.Context, ws string, reqs []Request) (meta.Step, error) {
	step, fromMemory, err := a.saveOnce(ctx, ws, reqs, true)
	if err != nil && fromMemory && ctx.Err() == nil && !errors.Is(err, engine.ErrSource) {
		step, _, err = a.saveOnce(ctx, ws, reqs, false)
	}
	if err != nil {
		_ = config.SetSaveError(ws, a.Redact(err.Error()))
	}
	return step, err
}

// hookAgents returns the agents whose hook is installed in a workspace.
func hookAgents(cfg config.Workspace) []string {
	if len(cfg.HookAgents) == 0 && cfg.Hooks {
		return []string{cfg.Agent}
	}
	return cfg.HookAgents
}

// describe fills in what the requests say about the conversation. The last one
// decides which conversation the step belongs to.
func describe(step *meta.Step, reqs []Request, prev meta.Step) {
	for _, r := range reqs {
		if r.AgentSessionID != "" && (r.Agent == "" || r.Agent == step.Agent) {
			step.AgentSessionID = r.AgentSessionID
		}
	}
	if step.AgentSessionID == "" && prev.Agent == step.Agent {
		step.AgentSessionID = prev.AgentSessionID // a manual save does not know it
	}
	for _, r := range reqs {
		if r.ToolCallID == "" || len(r.ToolCallID) > 256 || r.AgentSessionID != step.AgentSessionID || r.Agent != step.Agent {
			continue
		}
		if r.SubagentID != "" {
			step.SubagentID = r.SubagentID
		} else {
			step.ToolCallIDs = append(step.ToolCallIDs, r.ToolCallID)
		}
	}
	if n := len(step.ToolCallIDs); n > 0 {
		step.SubagentID = ""
		step.ToolCallIDs = step.ToolCallIDs[max(0, n-maxListed):]
	}
	last := reqs[len(reqs)-1]
	step.Note, step.RewoundFrom = last.note, last.rewoundFrom
}

func (a *App) saveOnce(ctx context.Context, ws string, reqs []Request, mayTrust bool) (_ meta.Step, trusted bool, _ error) {
	start := time.Now()
	last := reqs[len(reqs)-1]
	cfg, _, err := workspaceConfig(ws)
	if err != nil {
		return meta.Step{}, trusted, err
	}
	t, err := a.target(config.Root{}, cfg)
	if err != nil {
		return meta.Step{}, trusted, err
	}
	if !mayTrust && t.cloud != nil {
		t.cloud.Forget(cfg.Session)
	}
	s, err := a.open(ctx, t, cfg.Session, cfg.Passphrase, "rw", "")
	if err != nil {
		return meta.Step{}, trusted, err
	}
	state, err := config.LoadState(ws)
	if err != nil {
		return meta.Step{}, trusted, err
	}
	if state.Writer == "" {
		state.Writer = newWriter()
	}
	known, ok := a.loadKnownHead(s)
	useMemory := mayTrust && ok && known.Hash == state.Head && state.Pending == ""
	trusted = useMemory || s.cached // a fresh start may help
	name := cfg.Agent
	if known.Step != nil && useMemory && slices.Contains(hookAgents(cfg), known.Step.Agent) {
		name = known.Step.Agent // a manual save belongs to the agent that ran last
	}
	for _, r := range reqs {
		if r.Agent != "" {
			name = r.Agent
		}
	}
	agent, err := a.agent(name)
	if err != nil {
		return meta.Step{}, false, err
	}
	if !useMemory {
		if !mayTrust {
			_ = os.RemoveAll(a.cacheDir(s))
		}
		if known, err = a.readHead(ctx, s, state); err != nil {
			return meta.Step{}, trusted, err
		}
		if known.Step == nil {
			// With TUPLEY_SESSION set, a first save works without init.
			if err := ensureSession(ctx, s, meta.Session{Agent: agent.Name(), WorkspacePath: ws}); err != nil {
				return meta.Step{}, trusted, err
			}
		}
	}
	var prev meta.Step
	if known.Step != nil {
		prev = *known.Step
	}

	step := meta.Step{
		Step: known.Head.Step + 1, SessionID: s.id, CreatedAt: start.UTC().Truncate(time.Millisecond),
		Trigger: last.Trigger, ToolName: last.ToolName, Coalesced: len(reqs),
		Agent: agent.Name(), WorkspacePath: ws, Hooks: cfg.Hooks, HookAgents: cfg.HookAgents,
		StatePaths: map[string]meta.StatePath{},
		Lockfiles:  workspace.Lockfiles(ws), Git: workspace.GitInfo(ctx, ws), Host: workspace.Host(),
	}
	if len(step.ToolName) > 256 {
		step.ToolName = step.ToolName[:256]
	}
	extra := map[string]string{}
	for n, p := range cfg.StatePaths {
		extra[n] = p
	}
	// allSecrets was asked for on the command line, and covers the state paths
	// too. The default covers the workspace only.
	allSecrets := false
	for _, r := range reqs {
		allSecrets = allSecrets || r.IncludeSecrets
		for n, p := range r.StatePaths {
			extra[n] = p
		}
	}
	describe(&step, reqs, prev)
	step.CallFrom = callFrom(ws, reqs)

	secrets, err := a.savesSecrets(t, cfg)
	if err != nil {
		return meta.Step{}, trusted, err
	}
	step.Secrets = secrets || allSecrets
	sources := []engine.Source{{
		Name: engine.WorkspaceSource, Path: ws, IgnoreRules: engine.DefaultIgnores, IncludeSecrets: step.Secrets,
	}}
	agentState, err := a.stateSource(ws, agent, extra, prev, step.StatePaths)
	if err != nil {
		return meta.Step{}, trusted, err
	}
	if len(agentState.Parts) > 0 {
		sources = append(sources, agentState)
	}
	if !t.loc.IsS3() && t.cloud == nil {
		for _, p := range append([]string{ws}, statePathList(step.StatePaths)...) {
			if overlaps(realPath(p), realPath(t.loc.Dir)) {
				return meta.Step{}, trusted, fmt.Errorf("the storage directory %s and the saved directory %s contain one another", t.loc.Dir, p)
			}
		}
	}

	eng, err := a.engine(ctx, s, engine.Config{Trusted: useMemory})
	if err != nil {
		return meta.Step{}, trusted, err
	}
	defer eng.Close(context.WithoutCancel(ctx))
	res, err := eng.Save(ctx, sources, engine.SaveOptions{Previous: prev.Snapshots, IncludeSecrets: allSecrets})
	if err != nil {
		return meta.Step{}, trusted, err
	}
	step.Snapshots = res.Snapshots
	step.SkippedSecrets = res.SkippedSecrets[:min(len(res.SkippedSecrets), maxListed)]
	changes, err := eng.Diff(ctx, prev.Snapshots[engine.WorkspaceSource], res.Snapshots[engine.WorkspaceSource])
	if err != nil {
		return meta.Step{}, trusted, err
	}
	step.Summary, step.ChangedFiles = summarize(changes)
	step.Summary.BytesUploaded = res.BytesUploaded
	step.DurationMs = time.Since(start).Milliseconds()

	if err := a.commit(ctx, ws, s, eng, step, &state, known.Version, useMemory); err != nil {
		return meta.Step{}, trusted, err
	}
	failed := ""
	if s.cloud != nil {
		err := s.cloud.PostCheckpoint(ctx, step, func(n int) (meta.Step, error) { return s.meta.Step(ctx, n) })
		if err != nil {
			// The data is safe; the next save sends the missing records.
			failed = fmt.Sprintf("step %d is saved, but Tupley Cloud was not told: %v", step.Step, err)
			a.Warn("%s", failed)
		}
	}
	_ = config.SetSaveError(ws, a.Redact(failed))
	return step, trusted, nil
}

// readHead reads the head and its step record, and checks that this workspace may
// save on top of them.
func (a *App) readHead(ctx context.Context, s *session, state config.State) (knownHead, error) {
	head, version, headBytes, err := s.meta.Head(ctx)
	if err != nil || head.Step == 0 {
		return knownHead{}, err
	}
	if err := checkOwnHead(s.id, head, headBytes, state); err != nil {
		return knownHead{}, err
	}
	step, err := s.meta.Step(ctx, head.Step)
	return knownHead{Hash: meta.ContentHash(headBytes), Version: version, Head: head, Step: &step}, err
}

// ensureSession writes the session record unless there is one.
func ensureSession(ctx context.Context, s *session, rec meta.Session) error {
	rec.ID, rec.CreatedAt = s.id, time.Now().UTC().Truncate(time.Millisecond)
	err := s.meta.CreateSession(ctx, rec)
	if errors.Is(err, meta.ErrConflict) {
		return nil
	}
	return err
}

// commit writes the step record, waits for the snapshot to be stored, writes the
// head, and remembers the new head.
func (a *App) commit(ctx context.Context, ws string, s *session, eng engine.Engine, step meta.Step, state *config.State, headVersion string, trusted bool) error {
	head := meta.Head{
		Step: step.Step, SnapshotID: step.Snapshots[engine.WorkspaceSource],
		UpdatedAt: time.Now().UTC(), Writer: state.Writer,
	}
	b, err := meta.EncodeHead(head)
	if err != nil {
		return err
	}
	state.Pending = meta.ContentHash(b)
	version, err := s.meta.Commit(ctx, step, b, headVersion, !trusted, func() error {
		if err := eng.Flush(ctx); err != nil {
			return err
		}
		return config.SaveState(ws, *state)
	})
	if errors.Is(err, meta.ErrConflict) {
		return fmt.Errorf("another writer saved to %s at the same time, so step %d was not saved: %w", s.id, step.Step, err)
	}
	if err != nil {
		return err
	}
	state.Head, state.Pending = state.Pending, ""
	if err := config.SaveState(ws, *state); err != nil {
		return err
	}
	a.rememberHead(s, knownHead{Hash: state.Head, Version: version, Head: head, Step: &step})
	return nil
}

// checkOwnHead makes sure the session has not moved on since this workspace
// last saved or restored it.
func checkOwnHead(id string, head meta.Head, headBytes []byte, st config.State) error {
	if head.Step == 0 {
		return nil
	}
	if h := meta.ContentHash(headBytes); h == st.Head || h == st.Pending {
		return nil
	}
	return fmt.Errorf("%w: %s is at step %d, saved by %s, and this workspace is not based on that step; "+
		"run `tupley restore %s` to continue from it, or `tupley fork %s` to branch off", ErrOtherWriter, id, head.Step, head.Writer, id, id)
}

// ErrOtherWriter means another workspace has taken over the session.
var ErrOtherWriter = errors.New("another writer owns this session")

// stateSource lists the agent state that exists now and records it in out. prev is
// the previous step.
func (a *App) stateSource(ws string, agent AgentAdapter, extra map[string]string, prev meta.Step, out map[string]meta.StatePath) (engine.Source, error) {
	src := engine.Source{Name: engine.StateSource}
	add := func(p StatePath, agentName string, exclude func(string) bool) error {
		if err := checkStatePath(p.Name, p.Path); err != nil {
			return err
		}
		if _, err := os.Stat(p.Path); errors.Is(err, os.ErrNotExist) {
			if p.Optional {
				return nil
			}
			return fmt.Errorf("state path %s: %s does not exist", p.Name, p.Path)
		} else if err != nil {
			return err
		}
		if _, dup := out[p.Name]; dup {
			return fmt.Errorf("state path name %q is used twice", p.Name)
		}
		out[p.Name] = meta.StatePath{Path: p.Path, Agent: agentName}
		src.Parts = append(src.Parts, engine.Part{Name: p.Name, Path: p.Path, Exclude: exclude})
		return nil
	}
	for _, p := range agent.StatePaths(ws, a.Home) {
		if err := add(p, agent.Name(), agent.ExcludeFile); err != nil {
			return src, err
		}
	}
	// After a restore into another directory an agent's files may still name the
	// old one, and the adapter does not recognise them until the agent has run
	// here. Keep what the previous step had, as long as it exists.
	if prev.Agent == agent.Name() {
		for _, n := range sortedKeys(prev.StatePaths) {
			p := StatePath{Name: n, Path: prev.StatePaths[n].Path, Optional: true}
			if _, known := out[n]; known || prev.StatePaths[n].Agent == "" {
				continue
			}
			to, err := agent.RestoreTargets([]StatePath{p}, ws, a.Home)
			if err != nil || to[n] == "" {
				continue
			}
			p.Path = to[n]
			if err := add(p, agent.Name(), agent.ExcludeFile); err != nil {
				return src, err
			}
		}
	}
	for _, n := range sortedKeys(extra) {
		if err := add(StatePath{Name: n, Path: extra[n]}, "", nil); err != nil {
			return src, err
		}
	}
	return src, nil
}

func statePathList(m map[string]meta.StatePath) []string {
	var out []string
	for _, p := range m {
		out = append(out, p.Path)
	}
	return out
}

func summarize(changes []engine.Change) (meta.Summary, []string) {
	var s meta.Summary
	files := []string{}
	for _, c := range changes {
		switch c.Kind {
		case engine.Added:
			s.Added++
		case engine.Modified:
			s.Modified++
		case engine.Deleted:
			s.Deleted++
		}
		if len(files) < maxListed {
			files = append(files, c.Path)
		}
	}
	return s, files
}

func newWriter() string {
	h, _ := os.Hostname()
	return h + "/" + meta.NewSessionID()[len("ses_"):]
}

// logDir is where hook and background saves write their logs.
func (a *App) logDir() string { return filepath.Join(config.Dir(a.Home), "logs") }

// OpenLog opens the hook log, starting a new file when it is over 5 MB.
func (a *App) OpenLog() (*os.File, error) {
	if err := os.MkdirAll(a.logDir(), 0o700); err != nil {
		return nil, err
	}
	p := filepath.Join(a.logDir(), "hook.log")
	if st, err := os.Stat(p); err == nil && st.Size() > 5<<20 {
		_ = os.Rename(p, p+".1")
	}
	return os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}
