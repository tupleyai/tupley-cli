package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tupleyai/tupley-cli/internal/cloud"
	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

// InitOptions are the flags of `tupley init`.
type InitOptions struct {
	Workspace  string
	Root       config.Root
	Agent      string // "" detects
	Session    string // attach to this session instead of creating one
	StatePaths map[string]string
	NoHooks    bool
	TupleyBin  string
	// Secrets is config.SecretsSave or config.SecretsSkip, or "" to keep what the
	// workspace has, which at first is the default of the storage.
	Secrets string
}

// InitResult says what init did.
type InitResult struct {
	Session    string   `json:"session"`
	Workspace  string   `json:"workspace"`
	Root       string   `json:"root"`
	Agent      string   `json:"agent"`
	HeadStep   int      `json:"headStep"` // not 0 when attached to an existing session
	Hooks      bool     `json:"hooksInstalled"`
	HookAgents []string `json:"hookAgents"` // whose hook is installed
	LocalStore bool     `json:"localStore"` // stored in ~/.tupley/store, with the key next to it
	Baseline   int      `json:"baselineStep,omitempty"`
	// SecretsSaved says whether saves include secret files such as .env. Skipped
	// are the secret files that the first step left out, and IgnoredDirs the
	// directories at the top of the workspace that are never saved.
	SecretsSaved   bool     `json:"secretsSaved"`
	SkippedSecrets []string `json:"skippedSecrets"`
	IgnoredDirs    []string `json:"ignoredDirs"`
	HookNotice     string   `json:"hookNotice,omitempty"`
	// Alerts says that a turn ends with a line if files that are not in Git are gone.
	Alerts bool `json:"alerts"`
	// Passphrase is set only when it was generated just now.
	Passphrase string   `json:"passphrase,omitempty"`
	Changes    []string `json:"changes"`
}

// Init connects a workspace to a session.
func (a *App) Init(ctx context.Context, o InitOptions) (InitResult, error) {
	r := InitResult{Workspace: o.Workspace, Changes: []string{}, HookAgents: []string{}, SkippedSecrets: []string{}, IgnoredDirs: []string{}}
	if o.Secrets != "" && o.Secrets != config.SecretsSave && o.Secrets != config.SecretsSkip {
		return r, fmt.Errorf("secrets is %q: want %s or %s", o.Secrets, config.SecretsSave, config.SecretsSkip)
	}
	if st, err := os.Stat(o.Workspace); err != nil || !st.IsDir() {
		return r, fmt.Errorf("workspace %s is not a directory", o.Workspace)
	}
	if realPath(o.Workspace) == realPath(a.Home) {
		return r, errors.New("the home directory cannot be a workspace: it holds Tupley's own files; use a subdirectory or --workspace")
	}
	unlock, err := lock(ctx, o.Workspace, true)
	if err != nil {
		return r, err
	}
	defer unlock()

	cfg, _, err := config.LoadWorkspace(o.Workspace)
	if err != nil {
		return r, err
	}
	if o.Session == "" && o.Secrets != "" {
		o.Session = cfg.Session // only the setting changes
	}
	if cfg.Session != "" && o.Session != cfg.Session {
		return r, fmt.Errorf("%s already belongs to %s; to start over, remove its .tupley directory (keep a copy of the passphrase)", o.Workspace, cfg.Session)
	}
	var agent AgentAdapter
	if o.Agent != "" {
		if agent, err = a.agent(o.Agent); err != nil {
			return r, err
		}
	} else {
		agent = a.detectAgent(o.Workspace)
	}
	hooked := []AgentAdapter{agent}
	if o.Agent == "" {
		for _, ad := range a.Agents {
			if f, ok := ad.(HookFinder); ok && ad.Name() != agent.Name() && f.Installed(o.Workspace, a.Home) {
				hooked = append(hooked, ad)
			}
		}
		if agent.Name() == GenericAgent && len(hooked) > 1 {
			hooked = hooked[1:]
			agent = hooked[0]
		}
	}
	t, err := a.target(o.Root, cfg)
	if errors.Is(err, config.ErrNoStorage) {
		t, err = a.target(config.Root{Root: engine.FileURL(config.LocalStore(a.Home))}, cfg)
	}
	if err != nil {
		return r, err
	}
	if t.cloud == nil && !t.loc.IsS3() {
		if err := os.MkdirAll(t.loc.Dir, 0o700); err != nil {
			return r, err
		}
		if overlaps(realPath(o.Workspace), realPath(t.loc.Dir)) {
			return r, fmt.Errorf("the storage directory %s and the workspace %s contain one another", t.loc.Dir, o.Workspace)
		}
	}

	if r.LocalStore = a.isLocalStore(t); r.LocalStore {
		if _, err := config.CreateLocalKey(a.Home, newPassphrase()); err != nil {
			return r, err
		}
	}

	id := o.Session
	attach := id != ""
	if attach {
		if err := checkSessionID(id); err != nil {
			return r, err
		}
	} else if t.cloud != nil {
		s, err := t.cloud.CreateSession(ctx, cloud.NewSession{Agent: agent.Name(), WorkspacePath: o.Workspace})
		if err != nil {
			return r, err
		}
		id = s.ID
	} else {
		id = meta.NewSessionID()
	}

	if t.cloud == nil && !r.LocalStore && cfg.Passphrase == "" && os.Getenv("TUPLEY_PASSPHRASE") == "" {
		if attach {
			return r, errors.New("set TUPLEY_PASSPHRASE to the passphrase of the existing session")
		}
		cfg.Passphrase = newPassphrase()
		r.Passphrase = cfg.Passphrase
	}
	s, err := a.open(ctx, t, id, cfg.Passphrase, "rw", "")
	if err != nil {
		return r, err
	}
	state, err := config.LoadState(o.Workspace)
	if err != nil {
		return r, err
	}
	if state.Writer == "" {
		state.Writer = newWriter()
	}
	// A session created just now is known to be empty.
	var head meta.Head
	var headBytes []byte
	if attach {
		if head, _, headBytes, err = s.meta.Head(ctx); err != nil {
			return r, err
		}
		if head.Step == 0 {
			if _, err := s.meta.Session(ctx); errors.Is(err, meta.ErrNotFound) && t.cloud == nil {
				return r, fmt.Errorf("there is no session %s at %s", id, t.loc)
			}
		}
	}
	// Creates the repository, or checks the passphrase of an existing one.
	eng, err := a.engine(ctx, s, engine.Config{New: !attach})
	if err != nil {
		return r, err
	}
	defer eng.Close(context.WithoutCancel(ctx))
	if err := ensureSession(ctx, s, meta.Session{Agent: agent.Name(), WorkspacePath: o.Workspace}); err != nil {
		return r, err
	}
	if err := eng.Flush(ctx); err != nil {
		return r, err
	}
	if !attach {
		a.rememberHead(s, knownHead{})
	}
	if head.Step > 0 {
		state.Head, state.Pending = meta.ContentHash(headBytes), "" // take over
	}

	cfg.Session, cfg.Root, cfg.Agent = id, t.root, agent.Name()
	if len(o.StatePaths) > 0 {
		cfg.StatePaths = o.StatePaths
	}
	if o.Secrets != "" {
		cfg.Secrets = o.Secrets
	}
	if r.SecretsSaved, err = a.savesSecrets(t, cfg); err != nil {
		return r, err
	}
	r.IgnoredDirs = ignoredDirs(o.Workspace)
	if err := config.SaveState(o.Workspace, state); err != nil {
		return r, err
	}
	if err := config.SaveWorkspace(o.Workspace, cfg); err != nil {
		return r, err
	}
	r.Session, r.Root, r.Agent, r.HeadStep = id, rootString(t), agent.Name(), head.Step
	r.Changes = append(r.Changes, "wrote "+config.Dir(o.Workspace)+" (configuration, kept out of git and checkpoints)")
	if t.cloud != nil {
		r.Changes = append(r.Changes, "session "+id+" in Tupley Cloud")
	} else {
		r.Changes = append(r.Changes, "session data at "+s.loc.String())
	}
	for _, ad := range hooked {
		if o.NoHooks || ad.Name() == GenericAgent {
			continue
		}
		change, notice, err := a.setHooks(o.Workspace, &cfg, ad, o.TupleyBin, true)
		if err != nil && ad.Name() == agent.Name() {
			return r, fmt.Errorf("the session is ready, but the %s hook could not be installed: %w", ad.Name(), err)
		} else if err != nil {
			a.Warn("the %s hook could not be installed: %v", ad.Name(), err)
			continue
		}
		r.Hooks, r.HookAgents = true, append(r.HookAgents, ad.Name())
		r.HookNotice = joinNotices(r.HookNotice, notice)
		r.Changes = append(r.Changes, change)
	}
	if r.Hooks && alertsShown(cfg) {
		r.Alerts = true
		r.Changes = append(r.Changes, AlertsNote)
	}
	if r.Hooks && !attach {
		// Without this the first tool call could not be undone.
		step, err := a.saveLocked(ctx, o.Workspace, []Request{{Trigger: "manual", note: meta.NoteBaseline}})
		if err != nil {
			a.Warn("the current state could not be saved, so the first tool call cannot be undone: %v", err)
			return r, nil
		}
		r.Baseline, r.HeadStep = step.Step, step.Step
		r.SkippedSecrets = append(r.SkippedSecrets, step.SkippedSecrets...)
		r.Changes = append(r.Changes, fmt.Sprintf("saved the workspace as it is now as step %d", step.Step))
	}
	return r, nil
}

// ignoredDirs names the directories at the top of a workspace that the default
// rules leave out. With a .tupleyignore the rules are the user's own, so it says
// nothing.
func ignoredDirs(ws string) []string {
	out := []string{}
	if _, err := os.Lstat(filepath.Join(ws, engine.IgnoreFile)); err == nil {
		return out
	}
	for _, rule := range engine.DefaultIgnores {
		name, isDir := strings.CutSuffix(rule, "/")
		if !isDir || strings.Contains(name, "/") {
			continue
		}
		if st, err := os.Lstat(filepath.Join(ws, name)); err == nil && st.IsDir() {
			out = append(out, rule)
		}
	}
	return out
}

// AlertsNote says what the line at the end of a turn is and how to turn it off.
const AlertsNote = "when a turn ends, the agent shows a line if files that are not in Git disappeared (`tupley hooks install --no-alert` turns this off)"

func joinNotices(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "\n" + b
}

func hookMoments(agent AgentAdapter) string {
	if agent.Name() == "claude-code" || agent.Name() == "codex" {
		return "before and after tool calls"
	}
	return "after every tool call"
}

// setHooks installs or removes the hook and says in one line what happened to
// which file.
func (a *App) setHooks(ws string, cfg *config.Workspace, agent AgentAdapter, bin string, install bool) (change, notice string, err error) {
	file := agent.HookFile(ws)
	before, statErr := os.ReadFile(file)
	if install {
		notice, err = agent.InstallHooks(ws, a.Home, bin)
	} else {
		err = agent.UninstallHooks(ws, a.Home)
	}
	if err != nil {
		return "", "", err
	}
	after, afterErr := os.ReadFile(file)
	switch {
	case bytes.Equal(before, after) && (statErr == nil) == (afterErr == nil):
		if install {
			change = "the " + agent.Name() + " hook was already in " + file
		} else {
			change = "there was no " + agent.Name() + " hook in " + file
		}
	case statErr != nil:
		change = "created " + file + " with the " + agent.Name() + " hook, which runs `" + bin + " save --hook` " + hookMoments(agent)
	case install:
		change = "added the " + agent.Name() + " hook to " + file + ", which runs `" + bin + " save --hook` " + hookMoments(agent)
	case afterErr != nil:
		change = "deleted " + file + ", which held only the " + agent.Name() + " hook"
	default:
		change = "removed the " + agent.Name() + " hook from " + file
	}
	names := slices.DeleteFunc(slices.Clone(hookAgents(*cfg)), func(n string) bool { return n == agent.Name() })
	if install {
		names = append(names, agent.Name())
	}
	cfg.HookAgents, cfg.Hooks = names, len(names) > 0
	return change, notice, config.SaveWorkspace(ws, *cfg)
}

// Hooks installs or removes the agent hook. It returns the agent's name and what
// was changed.
func (a *App) Hooks(ws, agentName, bin string, install bool) (name, change, notice string, err error) {
	cfg, ok, err := config.LoadWorkspace(ws)
	if err != nil {
		return "", "", "", err
	}
	if !ok {
		return "", "", "", fmt.Errorf("%s is not set up: run `tupley init`", ws)
	}
	if installed := hookAgents(cfg); agentName == "" && !install && len(installed) > 1 {
		var changes []string
		for _, n := range installed {
			_, c, _, err := a.Hooks(ws, n, bin, false)
			if err != nil {
				return "", "", "", err
			}
			changes = append(changes, c)
		}
		return strings.Join(installed, ", "), strings.Join(changes, "\n"), "", nil
	}
	if agentName == "" {
		agentName = cfg.Agent
	}
	agent, err := a.agent(agentName)
	if err != nil {
		return "", "", "", err
	}
	if install && (cfg.Agent == GenericAgent || cfg.Agent == "") {
		cfg.Agent = agent.Name()
	}
	change, notice, err = a.setHooks(ws, &cfg, agent, bin, install)
	return agent.Name(), change, notice, err
}

func rootString(t target) string {
	if t.cloud != nil {
		return config.CloudRoot
	}
	return t.loc.String()
}

// Login stores an API key.
func (a *App) Login(token string) error {
	g, err := config.LoadGlobal(a.Home)
	if err != nil {
		return err
	}
	g.Token = token
	return config.SaveGlobal(a.Home, g)
}
