package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/tupleyai/tupley-cli/internal/agent"
	"github.com/tupleyai/tupley-cli/internal/cloud"
	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/convo"
	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
	"github.com/tupleyai/tupley-cli/internal/retryfs"
	"github.com/tupleyai/tupley-cli/internal/workspace"
)

// RewindOptions are the flags of `tupley undo` and `tupley rewind`.
type RewindOptions struct {
	Workspace string
	Step      int // 0 means undo: the state before the last tool call
	FilesOnly bool
	// MoveHead also puts HEAD at the commit of the step, where the history is kept
	// outside the workspace (a linked worktree) and so does not go back by itself.
	MoveHead  bool
	DryRun    bool
	Yes       bool
	TupleyBin string
	// Confirm is asked before anything changes, unless Yes is set.
	Confirm func(RewindResult) (bool, error)
	// ConfirmPushed is asked after Confirm if MoveHead would leave pushed commits
	// behind. If it is nil or says no, HEAD stays and the rest goes on. Yes does not
	// answer it: whoever passed it may not know about the push.
	ConfirmPushed func(Pushed) (bool, error)
	leavePushed   bool // its answer
}

// RewindResult says what a rewind did, or with DryRun, what it would do.
type RewindResult struct {
	Session   string          `json:"session"`
	Workspace string          `json:"workspace"`
	DryRun    bool            `json:"dryRun"`
	Step      int             `json:"step"` // the one gone back to
	HeadStep  int             `json:"headStep"`
	Undone    *meta.Step      `json:"undone,omitempty"` // undo: the step that was taken back
	Changes   []engine.Change `json:"changes"`          // what happened to the files on disk
	Kept      []string        `json:"kept"`             // left alone, because saves do not cover them
	// NotWritten are files of the step that the system of this machine cannot hold.
	NotWritten []engine.NotWritten `json:"notWritten"`
	// SecretsNotSaved are the secret files that the step did not save, so they
	// stay as they are now. SecretsMissing are those of them that are gone.
	SecretsNotSaved []string `json:"secretsNotSaved"`
	SecretsMissing  []string `json:"secretsMissing"`

	Agent          string `json:"agent,omitempty"`
	AgentSessionID string `json:"agentSessionId,omitempty"`
	// Conversation is true if the agent's conversation goes back too, and
	// ConversationComplete if it ends exactly at the step. Note explains.
	Conversation         bool     `json:"conversation"`
	ConversationComplete bool     `json:"conversationComplete"`
	Notes                []string `json:"notes"`
	// Git is set if HEAD is not where it was at the step. With DryRun it says what
	// is expected, and only for a linked worktree.
	Git *GitState `json:"git,omitempty"`

	SavedStep       int        `json:"savedStep,omitempty"` // the state before the rewind
	NewStep         int        `json:"newStep,omitempty"`
	InstallCommands [][]string `json:"installCommands"` // only if lockfiles changed
	ResumeCommand   []string   `json:"resumeCommand"`
}

// ErrNothingToUndo means that there is no earlier step.
var ErrNothingToUndo = errors.New("nothing to undo")

// ErrNotConfirmed means that the user said no.
var ErrNotConfirmed = errors.New("stopped; nothing was changed")

// ErrAgentRunning means that an agent is at work in the workspace.
var ErrAgentRunning = errors.New("a coding agent is running in this workspace")

// unsavedSecrets lists the secret files of the workspace that a step left out,
// and which of them are not on disk now: those cannot come back.
func unsavedSecrets(ws string, step meta.Step) (all, missing []string) {
	all, missing = []string{}, []string{}
	for _, p := range step.SkippedSecrets {
		if strings.Contains(p, ":") {
			continue // inside a state path
		}
		all = append(all, p)
		if _, err := os.Lstat(filepath.Join(ws, filepath.FromSlash(p))); errors.Is(err, os.ErrNotExist) {
			missing = append(missing, p)
		}
	}
	return all, missing
}

// lastUndoable finds the step that undo takes back. Between are steps after it that
// hold changes which no call made.
func lastUndoable(ctx context.Context, s *session, head int) (undone meta.Step, between []int, err error) {
	for n := head; n > 1; {
		step, err := s.meta.Step(ctx, n)
		if err != nil {
			return step, nil, err
		}
		changed := step.Summary.Added+step.Summary.Modified+step.Summary.Deleted > 0
		switch {
		case step.RewoundFrom > 0 && step.RewoundFrom < n:
			n = step.RewoundFrom // everything between was undone already
			between = nil
		case step.Before():
			between = append(between, n)
			n--
		case step.Note == meta.NoteBeforeRewind, step.Trigger != "tool" && !changed:
			n--
		default:
			return step, between, nil
		}
	}
	return meta.Step{}, nil, ErrNothingToUndo
}

// stateBefore finds the step with the files as they were when the calls of a step
// began. That is the one before it, unless other calls ran at the same time: then
// the hook before one of those may have saved half of what this call did.
func stateBefore(ctx context.Context, s *session, step meta.Step) (int, error) {
	n := step.Step - 1
	for ; step.CallFrom > 0 && n > step.CallFrom; n-- {
		if b, err := s.meta.Step(ctx, n); err != nil {
			return 0, err
		} else if !b.Before() {
			break
		}
	}
	return n, nil
}

// conversationSource says which step has the conversation to go back to.
type conversationSource struct {
	step   meta.Step
	before bool // cut before the call of the step instead of after it
}

// rewindPlan is what is decided before anything changes.
type rewindPlan struct {
	target meta.Step
	conv   *conversationSource
	head   int
}

func (a *App) planRewind(ctx context.Context, s *session, o RewindOptions, r *RewindResult) (p rewindPlan, err error) {
	head, _, err := pickStep(ctx, s, 0)
	if err != nil {
		return p, err
	}
	p.head, r.HeadStep = head.Step, head.Step
	n := o.Step
	if n == 0 {
		undone, between, err := lastUndoable(ctx, s, head.Step)
		if err != nil {
			return p, err
		}
		r.Undone = &undone
		if n, err = stateBefore(ctx, s, undone); err != nil {
			return p, err
		}
		for _, b := range between {
			r.Notes = append(r.Notes, fmt.Sprintf("step %d has changes that were made after that call, maybe by you; they go back too", b))
		}
	}
	if p.target, _, err = pickStep(ctx, s, n); err != nil {
		return p, err
	}
	r.Step = p.target.Step
	if o.FilesOnly {
		return p, nil
	}

	of := func(step meta.Step, before bool) {
		p.conv = &conversationSource{step, before}
		r.Agent, r.AgentSessionID = step.Agent, step.AgentSessionID
	}
	// A step before a call has the conversation of the step before it.
	last := p.target
	for last.Before() && last.Step > 1 {
		if last, err = s.meta.Step(ctx, last.Step-1); err != nil {
			return p, err
		}
	}
	switch u := r.Undone; {
	case u != nil && u.AgentSessionID != "" && (u.AgentSessionID != last.AgentSessionID || u.Agent != last.Agent):
		of(*u, u.Trigger == "tool") // the first call of a conversation
	case last.AgentSessionID != "" && !last.Before():
		of(last, false)
	default: // before the first call: the conversation that came next
		for n := p.target.Step + 1; n <= min(head.Step, p.target.Step+50); n++ {
			step, err := s.meta.Step(ctx, n)
			if err != nil {
				return p, err
			}
			if step.AgentSessionID != "" && !step.Before() {
				of(step, step.Trigger == "tool")
				break
			}
		}
	}
	if p.conv == nil {
		return p, nil
	}
	if !agent.CanCut(r.Agent) {
		r.Notes = append(r.Notes, fmt.Sprintf("only the files go back: Tupley cannot take back a conversation of %q in place", r.Agent))
		p.conv = nil
		return p, nil
	}
	r.Conversation = true
	others := map[string]bool{}
	for n := head.Step; n > max(p.target.Step, head.Step-200); n-- {
		step, err := s.meta.Step(ctx, n)
		if err != nil {
			return p, err
		}
		if step.AgentSessionID != "" && step.AgentSessionID != r.AgentSessionID {
			others[step.AgentSessionID] = true
		}
	}
	if len(others) > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf("%d other conversation(s) worked here after step %d; their changes to files go back too, but they will still remember making them", len(others), p.target.Step))
	}
	return p, nil
}

// Rewind puts the files and the conversation of a workspace back to an earlier
// step, in place. It only ever adds steps: one with the state before, and one
// with the state after.
func (a *App) Rewind(ctx context.Context, o RewindOptions) (r RewindResult, err error) {
	r = RewindResult{Workspace: o.Workspace, DryRun: o.DryRun, Changes: []engine.Change{}, Kept: []string{}, Notes: []string{}, InstallCommands: [][]string{}, NotWritten: []engine.NotWritten{},
		SecretsNotSaved: []string{}, SecretsMissing: []string{}}
	if err := a.CheckReady(o.Workspace); err != nil {
		return r, err
	}
	if running := runningAgents(ctx, o.Workspace); len(running) > 0 {
		who := strings.Join(running, ", ")
		if !o.FilesOnly && !o.DryRun {
			return r, fmt.Errorf("%w: %s. It would go on with what it has in memory and write over the conversation. Quit it, run this again, and then resume it. (--files-only changes only the files)", ErrAgentRunning, who)
		}
		r.Notes = append(r.Notes, "still running in this workspace: "+who)
	}
	if !o.DryRun {
		if _, err := a.Drain(ctx, o.Workspace); err != nil { // saves of a hook that are still waiting
			return r, fmt.Errorf("nothing was changed, because the current state could not be saved: %w", err)
		}
	}
	cfg, _, err := workspaceConfig(o.Workspace)
	if err != nil {
		return r, err
	}
	t, err := a.target(config.Root{}, cfg)
	if err != nil {
		return r, err
	}
	purpose := cloud.PurposeRestore
	if o.DryRun {
		purpose = cloud.PurposeRead
	}
	s, err := a.open(ctx, t, cfg.Session, cfg.Passphrase, "ro", purpose)
	if err != nil {
		return r, err
	}
	r.Session = s.id
	plan, err := a.planRewind(ctx, s, o, &r)
	if err != nil {
		return r, err
	}
	files, ok := plan.target.Snapshots[engine.WorkspaceSource]
	if !ok {
		return r, fmt.Errorf("step %d has no workspace snapshot", plan.target.Step)
	}
	r.SecretsNotSaved, r.SecretsMissing = unsavedSecrets(o.Workspace, plan.target)
	secrets, err := a.savesSecrets(t, cfg)
	if err != nil {
		return r, err
	}
	if o.DryRun || !o.Yes {
		eng, err := a.openLatest(ctx, s)
		if err != nil {
			return r, err
		}
		res, err := eng.Revert(ctx, files, o.Workspace, engine.RevertOptions{
			IgnoreRules: engine.DefaultIgnores, DryRun: true, Secrets: plan.target.Secrets, CurrentSecrets: secrets,
		})
		eng.Close(context.WithoutCancel(ctx))
		if err != nil {
			return r, err
		}
		r.Changes, r.Kept = append(r.Changes, res.Changes...), append(r.Kept, res.Kept...)
		r.NotWritten = append(r.NotWritten, res.NotWritten...)
		if workspace.LinkedGit(o.Workspace) { // elsewhere .git goes back with the files
			if r.Git = gitState(ctx, o.Workspace, plan.target); r.Git != nil && o.MoveHead {
				r.Git.NotMoved = cannotMoveHead(ctx, o.Workspace, r.Git, plan.target)
			}
		}
		if o.DryRun {
			return r, nil
		}
		if o.Confirm == nil {
			return r, ErrNotConfirmed
		}
		if yes, err := o.Confirm(r); err != nil {
			return r, err
		} else if !yes {
			return r, ErrNotConfirmed
		}
		if g := r.Git; o.MoveHead && g != nil && g.Pushed != nil && g.NotMoved == "" && o.ConfirmPushed != nil {
			if o.leavePushed, err = o.ConfirmPushed(*g.Pushed); err != nil {
				return r, err
			}
		}
	}

	unlock, err := lock(ctx, o.Workspace, true)
	if err != nil {
		return r, err
	}
	defer unlock()
	before, err := a.saveLocked(ctx, o.Workspace, []Request{{
		Trigger: "manual", Agent: r.Agent, AgentSessionID: r.AgentSessionID, note: meta.NoteBeforeRewind,
	}})
	if err != nil {
		return r, fmt.Errorf("nothing was changed, because the current state could not be saved first: %w", err)
	}
	if before.Step != plan.head+1 {
		return r, fmt.Errorf("nothing was changed: another step was saved in the meantime; the session is now at step %d", before.Step)
	}
	r.SavedStep = before.Step
	if err := a.rewindTo(ctx, o, s, cfg, plan, before, files, &r); err != nil {
		return r, fmt.Errorf("the rewind did not finish, but the state before it is saved; go back to it with `tupley rewind %d`: %w", before.Step, err)
	}
	return r, nil
}

func (a *App) openLatest(ctx context.Context, s *session) (engine.Engine, error) {
	_, known, err := pickStep(ctx, s, 0)
	if err != nil {
		return nil, err
	}
	return a.engine(ctx, s, engine.Config{ReadOnly: true, Trusted: a.upToDate(s, known)})
}

func (a *App) rewindTo(ctx context.Context, o RewindOptions, s *session, cfg config.Workspace, plan rewindPlan, before meta.Step, files string, r *RewindResult) error {
	eng, err := a.openLatest(ctx, s)
	if err != nil {
		return err
	}
	defer eng.Close(context.WithoutCancel(ctx))

	// Read the conversation before changing anything.
	var conv convo.Conversation
	var ad AgentAdapter
	if c := plan.conv; c != nil {
		if ad, err = a.agent(c.step.Agent); err != nil {
			return err
		}
		if c.before {
			conv, err = convo.Before(ctx, eng, c.step)
		} else {
			conv, err = convo.At(ctx, s.meta, eng, c.step, before.Step)
		}
		if errors.Is(err, convo.ErrNone) {
			r.Conversation = false
			r.Notes = append(r.Notes, "only the files went back: the conversation of the step is not in the checkpoint")
			plan.conv = nil
		} else if err != nil {
			return err
		}
	}

	res, err := eng.Revert(ctx, files, o.Workspace, engine.RevertOptions{
		IgnoreRules: engine.DefaultIgnores, Captured: before.Snapshots[engine.WorkspaceSource], Secrets: plan.target.Secrets,
	})
	r.Changes, r.Kept = append([]engine.Change{}, res.Changes...), append([]string{}, res.Kept...)
	r.NotWritten = append([]engine.NotWritten{}, res.NotWritten...)
	if err != nil {
		return err
	}
	if !o.FilesOnly {
		if err := a.revertCustomState(ctx, eng, cfg, plan.target, before, r); err != nil {
			return err
		}
	}
	if plan.conv != nil {
		r.ConversationComplete = conv.Complete
		if !conv.Complete {
			r.Notes = append(r.Notes, "the conversation ends one call before the files: "+conv.Why)
		}
		step := plan.conv.step
		if err := a.writeConversation(ad, step, conv, o.Workspace); err != nil {
			return err
		}
		if err := a.revertTasks(ctx, eng, ad, step, before, o.Workspace); err != nil {
			return err
		}
		r.ResumeCommand = ad.ResumeCommand(step.AgentSessionID)
	}
	if r.Git = gitState(ctx, o.Workspace, plan.target); r.Git != nil && o.MoveHead {
		moveHead(ctx, o.Workspace, r.Git, plan.target, o.leavePushed)
	}
	// The hook files are part of the workspace; an old step may not have them.
	for _, name := range hookAgents(cfg) {
		if h, err := a.agent(name); err == nil && h.Name() != GenericAgent {
			if _, err := h.InstallHooks(o.Workspace, a.Home, o.TupleyBin); err != nil {
				a.Warn("the %s hook could not be installed again: %v", name, err)
			}
		}
	}
	after, err := a.saveLocked(ctx, o.Workspace, []Request{{
		Trigger: "manual", Agent: r.Agent, AgentSessionID: r.AgentSessionID, rewoundFrom: plan.target.Step,
	}})
	if err != nil {
		return err
	}
	r.NewStep, r.HeadStep = after.Step, after.Step
	if !maps.Equal(before.Lockfiles, after.Lockfiles) {
		r.InstallCommands = append(r.InstallCommands, workspace.InstallCommands(o.Workspace)...)
	}
	return nil
}

// placeState says where the state paths of an agent are on this machine.
func (a *App) placeState(ad AgentAdapter, step meta.Step, ws string) (map[string]string, error) {
	var saved []StatePath
	for _, n := range sortedKeys(step.StatePaths) {
		if step.StatePaths[n].Agent != "" {
			saved = append(saved, StatePath{Name: n, Path: step.StatePaths[n].Path})
		}
	}
	return ad.RestoreTargets(saved, ws, a.Home)
}

// writeConversation puts a transcript, and the files it needs, where the agent
// looks for them. Other conversations are not touched.
func (a *App) writeConversation(ad AgentAdapter, step meta.Step, c convo.Conversation, ws string) error {
	placed, err := a.placeState(ad, step, ws)
	if err != nil {
		return err
	}
	for i, f := range append([]convo.File{c.Transcript}, c.Extra...) {
		to := placed[f.Part]
		if to == "" {
			// The part first appeared in a later step.
			one, err := ad.RestoreTargets([]StatePath{{Name: f.Part, Path: step.StatePaths[f.Part].Path}}, ws, a.Home)
			if err != nil || one[f.Part] == "" {
				return fmt.Errorf("%s cannot place state path %q on this machine", ad.Name(), f.Part)
			}
			to = one[f.Part]
		}
		to = filepath.Join(to, filepath.FromSlash(f.Rel))
		if _, err := os.Lstat(to); err == nil && i > 0 {
			continue // tool results never change
		}
		if err := replaceFile(to, f.Data); err != nil {
			return err
		}
	}
	return nil
}

// replaceFile writes a private file so that nobody sees half of it.
func replaceFile(file string, data []byte) error {
	if real, err := filepath.EvalSymlinks(file); err == nil {
		file = real
	}
	if old, err := os.ReadFile(file); err == nil && bytes.Equal(old, data) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if st, err := os.Stat(file); err == nil {
		mode = st.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".tupley-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err := errors.Join(err, tmp.Chmod(mode), tmp.Close()); err != nil {
		return err
	}
	return retryfs.Rename(tmp.Name(), file)
}

// revertTasks puts back the task list of a conversation, if the step has one.
func (a *App) revertTasks(ctx context.Context, eng engine.Engine, ad AgentAdapter, step, before meta.Step, ws string) error {
	for n := range step.StatePaths {
		if _, saved := before.StatePaths[n]; !saved || !agent.TaskState(step.Agent, step.AgentSessionID, n) {
			continue
		}
		placed, err := a.placeState(ad, step, ws)
		if err != nil {
			return err
		}
		if _, err := eng.Revert(ctx, step.Snapshots[engine.StateSource], placed[n], engine.RevertOptions{
			Sub: n, Captured: before.Snapshots[engine.StateSource], CapturedSub: n,
		}); err != nil {
			return err
		}
	}
	return nil
}

// revertCustomState puts back what the user asked to save with --state-path.
func (a *App) revertCustomState(ctx context.Context, eng engine.Engine, cfg config.Workspace, target, before meta.Step, r *RewindResult) error {
	from, now := target.Snapshots[engine.StateSource], before.Snapshots[engine.StateSource]
	for _, n := range sortedKeys(cfg.StatePaths) {
		to := cfg.StatePaths[n]
		if p, ok := target.StatePaths[n]; !ok || p.Agent != "" {
			r.Notes = append(r.Notes, fmt.Sprintf("state path %s was left alone: step %d does not have it", n, target.Step))
			continue
		}
		st, err := os.Stat(to)
		if err != nil {
			return err
		}
		if st.IsDir() {
			res, err := eng.Revert(ctx, from, to, engine.RevertOptions{Sub: n, Captured: now, CapturedSub: n})
			if err != nil {
				return fmt.Errorf("state path %s: %w", n, err)
			}
			if len(res.Kept) > 0 {
				r.Notes = append(r.Notes, fmt.Sprintf("%d file(s) in state path %s were left alone", len(res.Kept), n))
			}
			for _, w := range res.NotWritten {
				r.Notes = append(r.Notes, fmt.Sprintf("%s in state path %s was not written: %s", ShowPath(w.Path), n, w.Reason))
			}
			continue
		}
		data, err := eng.SnapshotFile(ctx, from, n)
		if err == nil {
			err = replaceFile(to, data)
		}
		if err != nil {
			return fmt.Errorf("state path %s: %w", n, err)
		}
	}
	return nil
}
