package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/tupleyai/tupley-cli/internal/cloud"
	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/convo"
	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
	"github.com/tupleyai/tupley-cli/internal/workspace"
)

// RestoreOptions are the flags of `tupley restore`.
type RestoreOptions struct {
	Session    string
	Step       int // 0 means the head
	Workspace  string
	Root       config.Root
	StatePaths map[string]string // where to put user-configured state, by name
	Force      bool              // restore over a non-empty workspace
	Install    bool
	NoHooks    bool
	TupleyBin  string
	Output     io.Writer // of the install commands
}

// RestoreResult says what restore did.
type RestoreResult struct {
	Session        string            `json:"session"`
	Step           int               `json:"step"`
	HeadStep       int               `json:"headStep"`
	Workspace      string            `json:"workspace"`
	StatePaths     map[string]string `json:"statePaths"`
	Agent          string            `json:"agent"`
	SkippedSecrets []string          `json:"skippedSecrets"` // were not in the checkpoint
	// NotWritten are files that the system of this machine cannot hold; in a state
	// path they are "part:path".
	NotWritten      []engine.NotWritten `json:"notWritten"`
	InstallCommands [][]string          `json:"installCommands"`
	Installed       bool                `json:"installed"`
	Hooks           bool                `json:"hooksInstalled"`
	HookNotice      string              `json:"hookNotice,omitempty"`
	ResumeCommand   []string            `json:"resumeCommand"`
	// ConversationNote is set when the conversation does not end exactly at the
	// step.
	ConversationNote string `json:"conversationNote,omitempty"`
}

// pickStep reads the head and step n, or the head's own step when n is 0.
func pickStep(ctx context.Context, s *session, n int) (meta.Step, knownHead, error) {
	head, version, headBytes, err := s.meta.Head(ctx)
	if err != nil {
		return meta.Step{}, knownHead{}, err
	}
	if head.Step == 0 {
		if _, err := s.meta.Session(ctx); errors.Is(err, meta.ErrNotFound) {
			return meta.Step{}, knownHead{}, fmt.Errorf("there is no session %s at %s", s.id, s.loc)
		}
		return meta.Step{}, knownHead{}, fmt.Errorf("%s has no saved steps yet", s.id)
	}
	if n == 0 {
		n = head.Step
	}
	if n < 1 || n > head.Step {
		return meta.Step{}, knownHead{}, fmt.Errorf("%s has steps 1 to %d, not %d", s.id, head.Step, n)
	}
	step, err := s.meta.Step(ctx, n)
	known := knownHead{Hash: meta.ContentHash(headBytes), Version: version, Head: head}
	if n == head.Step {
		known.Step = &step
	}
	return step, known, err
}

// Restore puts one step on disk and makes the workspace the session's writer.
func (a *App) Restore(ctx context.Context, o RestoreOptions) (RestoreResult, error) {
	r := RestoreResult{Session: o.Session, Workspace: o.Workspace, StatePaths: map[string]string{}, NotWritten: []engine.NotWritten{}}
	if realPath(o.Workspace) == realPath(a.Home) {
		return r, errors.New("refusing to restore into the home directory; use --workspace")
	}
	cfg, _, err := config.LoadWorkspace(o.Workspace)
	if err != nil {
		return r, err
	}
	t, err := a.target(o.Root, cfg)
	if err != nil {
		return r, err
	}
	s, err := a.open(ctx, t, o.Session, cfg.Passphrase, "ro", cloud.PurposeRestore)
	if err != nil {
		return r, err
	}
	step, known, err := pickStep(ctx, s, o.Step)
	if err != nil {
		return r, err
	}
	r.Step, r.HeadStep, r.Agent, r.SkippedSecrets = step.Step, known.Head.Step, step.Agent, step.SkippedSecrets
	agent, err := a.agent(step.Agent)
	if err != nil {
		return r, err
	}

	// Decide where everything goes before touching the disk.
	targets := map[string]string{engine.WorkspaceSource: o.Workspace}
	var agentPaths []StatePath
	custom := map[string]string{}
	for _, name := range sortedKeys(step.StatePaths) {
		p := step.StatePaths[name]
		to, given := o.StatePaths[name]
		switch {
		case given:
		case p.Agent != "":
			agentPaths = append(agentPaths, StatePath{Name: name, Path: p.Path})
			continue
		default:
			to = p.Path
		}
		if err := checkStatePath(name, to); err != nil {
			return r, err
		}
		r.StatePaths[name] = to
		if p.Agent == "" {
			custom[name] = to
		}
	}
	for name := range o.StatePaths {
		if _, ok := step.StatePaths[name]; !ok {
			return r, fmt.Errorf("step %d has no state path %q", step.Step, name)
		}
	}
	if len(agentPaths) > 0 {
		placed, err := agent.RestoreTargets(agentPaths, o.Workspace, a.Home)
		if err != nil {
			return r, err
		}
		for _, p := range agentPaths {
			if placed[p.Name] == "" {
				return r, fmt.Errorf("%s cannot place state path %q on this machine", agent.Name(), p.Name)
			}
			r.StatePaths[p.Name] = placed[p.Name]
		}
	}
	for name, to := range r.StatePaths {
		targets[engine.StateSource+"/"+name] = to
	}

	if err := os.MkdirAll(o.Workspace, 0o755); err != nil {
		return r, err
	}
	if !o.Force {
		entries, err := os.ReadDir(o.Workspace)
		if err != nil {
			return r, err
		}
		for _, e := range entries {
			if e.Name() != engine.LocalDir {
				return r, fmt.Errorf("%s is not empty; use --force to make it match the checkpoint (files that are not in it are deleted, except ignored files and secrets)", o.Workspace)
			}
		}
	}
	unlock, err := lock(ctx, o.Workspace, true)
	if err != nil {
		return r, err
	}
	defer unlock()
	trusted := a.upToDate(s, known)
	eng, err := a.engine(ctx, s, engine.Config{ReadOnly: true, Trusted: trusted})
	if err != nil {
		return r, err
	}
	defer eng.Close(context.WithoutCancel(ctx))
	for _, src := range []string{engine.WorkspaceSource, engine.StateSource} {
		id, ok := step.Snapshots[src]
		if !ok {
			if src == engine.WorkspaceSource {
				return r, fmt.Errorf("step %d has no workspace snapshot", step.Step)
			}
			continue
		}
		opts := engine.RestoreOptions{}
		if src == engine.WorkspaceSource {
			opts = engine.RestoreOptions{Prune: o.Force, IgnoreRules: engine.DefaultIgnores}
		}
		opts.NotWritten = func(part string, n engine.NotWritten) {
			if src != engine.WorkspaceSource {
				n.Path = part + ":" + n.Path
			}
			r.NotWritten = append(r.NotWritten, n)
		}
		if err := eng.Restore(ctx, id, targets, opts); err != nil {
			return r, err
		}
	}

	if r.ConversationNote, err = a.finishConversation(ctx, s, eng, agent, step, known.Head.Step, r.StatePaths); err != nil {
		return r, fmt.Errorf("the files are restored, but the conversation is not: %w", err)
	}

	if !trusted && known.Step != nil && eng.Flush(ctx) == nil {
		a.rememberHead(s, known) // lets the first save here start without reading
	}

	state, err := config.LoadState(o.Workspace)
	if err != nil {
		return r, err
	}
	if state.Writer == "" {
		state.Writer = newWriter()
	}
	state.Head, state.Pending = known.Hash, ""
	cfg.Session, cfg.Root, cfg.Agent, cfg.StatePaths, cfg.Hooks = s.id, t.root, step.Agent, custom, false
	cfg.HookAgents = nil
	if err := config.SaveState(o.Workspace, state); err != nil {
		return r, err
	}
	if err := config.SaveWorkspace(o.Workspace, cfg); err != nil {
		return r, err
	}
	hooked := step.HookAgents
	if len(hooked) == 0 && step.Hooks {
		hooked = []string{step.Agent}
	}
	for _, name := range hooked {
		h, err := a.agent(name)
		if err != nil {
			a.Warn("the files are restored, but not the %s hook: %v", name, err)
			continue
		}
		if o.NoHooks {
			// The checkpoint brought the old machine's hook file with it.
			if _, _, err := a.setHooks(o.Workspace, &cfg, h, "", false); err != nil {
				a.Warn("the files are restored, but the %s hook in them could not be removed: %v", name, err)
			}
			continue
		}
		// The binary may live somewhere else on this machine.
		_, notice, err := a.setHooks(o.Workspace, &cfg, h, o.TupleyBin, true)
		if err != nil {
			a.Warn("the files are restored, but the %s hook could not be installed: %v", name, err)
			continue
		}
		r.Hooks, r.HookNotice = true, joinNotices(r.HookNotice, notice)
	}

	r.ResumeCommand = agent.ResumeCommand(step.AgentSessionID)
	r.InstallCommands = workspace.InstallCommands(o.Workspace)
	if o.Install {
		for _, argv := range r.InstallCommands {
			cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
			cmd.Dir, cmd.Stdout, cmd.Stderr = o.Workspace, o.Output, o.Output
			if err := cmd.Run(); err != nil {
				return r, fmt.Errorf("the files are restored, but `%s` failed: %w", strings.Join(argv, " "), err)
			}
		}
		r.Installed = true
	}
	return r, nil
}

// finishConversation makes the restored transcript end with the result of the
// step's tool call, which is only in the step after it. The note says why if that
// is not possible.
func (a *App) finishConversation(ctx context.Context, s *session, eng engine.Engine, ad AgentAdapter, step meta.Step, head int, placed map[string]string) (note string, err error) {
	c, err := convo.At(ctx, s.meta, eng, step, head)
	if errors.Is(err, convo.ErrNone) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !c.Complete {
		return "the conversation ends one call before the files: " + c.Why, nil
	}
	for _, f := range append([]convo.File{c.Transcript}, c.Extra...) {
		if placed[f.Part] == "" {
			return "", fmt.Errorf("%s cannot place state path %q", ad.Name(), f.Part)
		}
		if err := replaceFile(filepath.Join(placed[f.Part], filepath.FromSlash(f.Rel)), f.Data); err != nil {
			return "", err
		}
	}
	return "", nil
}

// ForkOptions are the flags of `tupley fork`.
type ForkOptions struct {
	Session   string
	Step      int // 0 means the head
	Workspace string
	Root      config.Root
}

// ForkResult names the new session.
type ForkResult struct {
	Session string      `json:"session"`
	Parent  meta.Parent `json:"parent"`
}

// Fork creates a session whose step 1 is a step of another session. In
// own-bucket mode both use the same passphrase.
func (a *App) Fork(ctx context.Context, o ForkOptions) (ForkResult, error) {
	var r ForkResult
	cfg, _, err := workspaceConfig(o.Workspace)
	if err != nil {
		return r, err
	}
	t, err := a.target(o.Root, cfg)
	if err != nil {
		return r, err
	}
	from, err := a.open(ctx, t, o.Session, cfg.Passphrase, "ro", cloud.PurposeRestore)
	if err != nil {
		return r, err
	}
	step, known, err := pickStep(ctx, from, o.Step)
	if err != nil {
		return r, err
	}
	src, err := a.engine(ctx, from, engine.Config{ReadOnly: true, Trusted: a.upToDate(from, known)})
	if err != nil {
		return r, err
	}
	defer src.Close(context.WithoutCancel(ctx))

	r.Parent = meta.Parent{SessionID: from.id, Step: step.Step}
	id := meta.NewSessionID()
	if t.cloud != nil {
		c, err := t.cloud.CreateSession(ctx, cloud.NewSession{Agent: step.Agent, WorkspacePath: step.WorkspacePath, Parent: &r.Parent})
		if err != nil {
			return r, err
		}
		id = c.ID
	}
	to, err := a.open(ctx, t, id, from.password, "rw", "")
	if err != nil {
		return r, err
	}
	dst, err := a.engine(ctx, to, engine.Config{New: true})
	if err != nil {
		return r, err
	}
	defer dst.Close(context.WithoutCancel(ctx))
	snapshots := maps.Clone(step.Snapshots)
	delete(snapshots, convo.FinalSource)
	// The fork does not have the later steps, so it needs a copy of the one that
	// completes the conversation.
	if c, err := convo.At(ctx, from.meta, src, step, known.Head.Step); err == nil && c.Final != "" {
		snapshots[convo.FinalSource], step.ToolCallIDs = c.Final, c.Calls
	} else if err != nil && !errors.Is(err, convo.ErrNone) {
		return r, err
	}
	res, err := dst.CopyFrom(ctx, src, snapshots)
	if err != nil {
		return r, err
	}
	if err := ensureSession(ctx, to, meta.Session{Agent: step.Agent, WorkspacePath: step.WorkspacePath, Parent: &r.Parent}); err != nil {
		return r, err
	}
	step.Step, step.SessionID, step.Snapshots = 1, id, res.Snapshots
	step.Trigger, step.ToolName, step.Coalesced = "manual", "", 1
	step.Note, step.RewoundFrom = "", 0
	step.CreatedAt = time.Now().UTC().Truncate(time.Millisecond)
	step.Summary, step.ChangedFiles = meta.Summary{BytesUploaded: res.BytesUploaded}, []string{}
	head, err := meta.EncodeHead(meta.Head{Step: 1, SnapshotID: res.Snapshots[engine.WorkspaceSource], UpdatedAt: step.CreatedAt, Writer: newWriter()})
	if err != nil {
		return r, err
	}
	if _, err := to.meta.Commit(ctx, step, head, "", false, func() error { return dst.Flush(ctx) }); err != nil {
		return r, err
	}
	if t.cloud != nil {
		if err := t.cloud.PostCheckpoint(ctx, step, func(n int) (meta.Step, error) { return to.meta.Step(ctx, n) }); err != nil {
			a.Warn("%s is saved, but Tupley Cloud was not told: %v", id, err)
		}
	}
	r.Session = id
	return r, nil
}

// ShellThen stands between two commands of which the second needs the first. The
// PowerShell that comes with Windows has no &&.
func ShellThen() string {
	if runtime.GOOS == "windows" {
		return "; "
	}
	return " && "
}

// ShellQuote formats an argv so that it can be pasted into a shell, which is taken to
// be PowerShell on Windows.
func ShellQuote(argv []string) string { return shellQuote(argv, runtime.GOOS == "windows") }

func shellQuote(argv []string, windows bool) string {
	out := make([]string, len(argv))
	for i, s := range argv {
		if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:@,+") == "" {
			out[i] = s
		} else if windows && !strings.ContainsAny(s, "\"$`%") {
			out[i] = `"` + s + `"` // cmd.exe and Git Bash read this one too
		} else if windows {
			out[i] = "'" + strings.ReplaceAll(s, "'", "''") + "'"
		} else {
			out[i] = "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return strings.Join(out, " ")
}
