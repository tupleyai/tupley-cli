package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/tupleyai/tupley-cli/internal/cloud"
	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

// parallel runs fn(0..n-1), at most 16 at a time, and joins the errors.
func parallel(n int, fn func(i int) error) error {
	errs := make([]error, n)
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			errs[i] = fn(i)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// openRead opens a session for reading; id "" means the workspace's own.
func (a *App) openRead(ctx context.Context, ws, id string, root config.Root) (*session, error) {
	cfg, _, err := workspaceConfig(ws)
	if err != nil {
		return nil, err
	}
	if id == "" {
		id = cfg.Session
	}
	if err := checkSessionID(id); err != nil {
		return nil, err
	}
	t, err := a.target(root, cfg)
	if err != nil {
		return nil, err
	}
	return a.open(ctx, t, id, cfg.Passphrase, "ro", cloud.PurposeRead)
}

// Log returns the steps of a session, newest first. Limit 0 means all.
func (a *App) Log(ctx context.Context, ws, id string, root config.Root, limit int) ([]meta.Step, error) {
	s, err := a.openRead(ctx, ws, id, root)
	if err != nil {
		return nil, err
	}
	head, _, _, err := s.meta.Head(ctx)
	if err != nil {
		return nil, err
	}
	if head.Step == 0 {
		if _, err := s.meta.Session(ctx); err != nil {
			return nil, fmt.Errorf("session %s: %w", s.id, err)
		}
	}
	n := head.Step
	if limit > 0 {
		n = min(n, limit)
	}
	steps := make([]meta.Step, n)
	err = parallel(n, func(i int) (err error) {
		steps[i], err = s.meta.Step(ctx, head.Step-i)
		return err
	})
	return steps, err
}

// Diff lists the workspace files that differ between two steps.
func (a *App) Diff(ctx context.Context, ws, id string, root config.Root, from, to int) ([]engine.Change, error) {
	s, err := a.openRead(ctx, ws, id, root)
	if err != nil {
		return nil, err
	}
	if from < 1 || to < 1 {
		return nil, errors.New("steps are numbered from 1")
	}
	// The later step first: it decides whether both exist.
	y, known, err := pickStep(ctx, s, max(from, to))
	if err != nil {
		return nil, err
	}
	x, err := s.meta.Step(ctx, min(from, to))
	if err != nil {
		return nil, err
	}
	if from > to {
		x, y = y, x
	}
	eng, err := a.engine(ctx, s, engine.Config{ReadOnly: true, Trusted: a.upToDate(s, known)})
	if err != nil {
		return nil, err
	}
	defer eng.Close(context.WithoutCancel(ctx))
	return eng.Diff(ctx, x.Snapshots[engine.WorkspaceSource], y.Snapshots[engine.WorkspaceSource])
}

// SessionInfo is one line of `tupley sessions`.
type SessionInfo struct {
	ID            string       `json:"id"`
	Name          string       `json:"name,omitempty"`
	Agent         string       `json:"agent"`
	WorkspacePath string       `json:"workspacePath"`
	Parent        *meta.Parent `json:"parent"`
	HeadStep      int          `json:"headStep"`
	CreatedAt     time.Time    `json:"createdAt"`
	UpdatedAt     time.Time    `json:"updatedAt"`
}

// Sessions lists the sessions in the configured root.
func (a *App) Sessions(ctx context.Context, ws string, root config.Root) ([]SessionInfo, error) {
	cfg, _, err := config.LoadWorkspace(ws)
	if err != nil {
		return nil, err
	}
	t, err := a.target(root, cfg)
	if err != nil {
		return nil, err
	}
	out := []SessionInfo{}
	if t.cloud != nil {
		list, err := t.cloud.ListSessions(ctx)
		for _, s := range list {
			out = append(out, SessionInfo{s.ID, s.Name, s.Agent, s.WorkspacePath, s.Parent, s.HeadStep, s.CreatedAt, s.UpdatedAt})
		}
		return out, err
	}
	ids, err := meta.ListSessions(ctx, t.loc)
	if err != nil {
		return nil, err
	}
	found := make([]*SessionInfo, len(ids))
	err = parallel(len(ids), func(i int) error {
		m, err := meta.Open(ctx, t.loc.Join("sessions", ids[i]))
		if err != nil {
			return err
		}
		s, err := m.Session(ctx)
		if errors.Is(err, meta.ErrNotFound) {
			return nil // init or fork did not finish
		}
		if err != nil {
			return fmt.Errorf("%s: %w", ids[i], err)
		}
		h, _, _, err := m.Head(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", ids[i], err)
		}
		found[i] = &SessionInfo{ids[i], s.Name, s.Agent, s.WorkspacePath, s.Parent, h.Step, s.CreatedAt, h.UpdatedAt}
		if h.Step == 0 {
			found[i].UpdatedAt = s.CreatedAt
		}
		return nil
	})
	for _, s := range found {
		if s != nil {
			out = append(out, *s)
		}
	}
	return out, err
}

// Status describes a workspace.
type Status struct {
	Workspace        string            `json:"workspace"`
	Configured       bool              `json:"configured"`
	Session          string            `json:"session,omitempty"`
	Root             string            `json:"root,omitempty"`
	Agent            string            `json:"agent,omitempty"`
	Hooks            bool              `json:"hooksInstalled"`
	HookAgents       []string          `json:"hookAgents"`
	StatePaths       map[string]string `json:"statePaths,omitempty"`
	PassphraseSource string            `json:"passphraseSource,omitempty"` // environment, workspace config, ~/.tupley/store.key, cloud or missing
	Head             *meta.Head        `json:"head"`
	// SecretsSaved says whether saves include secret files such as .env.
	SecretsSaved bool `json:"secretsSaved"`
	// Alerts says whether a turn that lost files which are not in Git ends with a line.
	// AlertsOff says that the workspace turned that off.
	Alerts    bool `json:"alerts"`
	AlertsOff bool `json:"alertsOff,omitempty"`
	// Owner is false when another workspace has saved to the session since.
	Owner   bool `json:"owner"`
	Waiting int  `json:"waiting"` // save requests in the queue
	// LastError is why the latest save failed; nil after one that worked.
	LastError *config.SaveError `json:"lastSaveError"`
	// OnDisk is the size of the session in a store on this machine; nil for a bucket
	// and for Tupley Cloud.
	OnDisk *int64 `json:"bytesOnDisk"`
}

// Status reads the configuration and the head.
func (a *App) Status(ctx context.Context, ws string) (Status, error) {
	st := Status{Workspace: ws}
	cfg, ok, err := workspaceConfig(ws)
	if err != nil || !ok {
		return st, err
	}
	st.Configured, st.Session, st.Agent, st.Hooks, st.StatePaths = true, cfg.Session, cfg.Agent, cfg.Hooks, cfg.StatePaths
	st.Alerts, st.AlertsOff = alertsShown(cfg), !cfg.AlertsOn()
	st.HookAgents, st.LastError = append([]string{}, hookAgents(cfg)...), config.LoadSaveError(ws)
	if st.Agent == "" {
		st.Agent = GenericAgent
	}
	t, err := a.target(config.Root{}, cfg)
	if err != nil {
		return st, err
	}
	st.Root = rootString(t)
	if st.SecretsSaved, err = a.savesSecrets(t, cfg); err != nil {
		return st, err
	}
	if st.PassphraseSource = "cloud"; t.cloud == nil {
		if _, st.PassphraseSource, err = a.passphrase(t, cfg.Passphrase); err != nil {
			return st, err
		}
	}
	entries, _ := os.ReadDir(queueDir(ws))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			st.Waiting++
		}
	}
	s, err := a.open(ctx, t, cfg.Session, cfg.Passphrase, "ro", cloud.PurposeRead)
	if err != nil {
		return st, err
	}
	head, _, headBytes, err := s.meta.Head(ctx)
	if err != nil {
		return st, err
	}
	state, err := config.LoadState(ws)
	if err != nil {
		return st, err
	}
	st.Owner = checkOwnHead(s.id, head, headBytes, state) == nil
	_, st.OnDisk = sessionOnDisk(s)
	if head.Step > 0 {
		st.Head = &head
	}
	return st, nil
}

// Check is one line of `tupley doctor`.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// StoreElsewhere returns the commands that make a workspace with the local store begin
// a new history on another disk or in a bucket. The steps so far stay where they are.
func StoreElsewhere() (disk, bucket string) {
	mount := "/mnt/DISK"
	if runtime.GOOS == "darwin" {
		mount = "/Volumes/DISK"
	}
	if runtime.GOOS == "windows" {
		mount = "D:"
	}
	start := "rm -r .tupley" + ShellThen() + "tupley init "
	return start + "--dir " + mount + "/tupley", start + "--bucket s3://BUCKET/tupley"
}

// Doctor checks the configuration, the credentials and write access. Later
// checks that depend on a failed one are left out.
func (a *App) Doctor(ctx context.Context, ws string, root config.Root) []Check {
	var out []Check
	add := func(name string, err error, detail string) bool {
		if err != nil {
			detail = a.Redact(err.Error())
		}
		out = append(out, Check{name, err == nil, detail})
		return err == nil
	}
	if p, err := exec.LookPath("git"); err != nil {
		add("git", nil, "not found; checkpoints work, but step records have no git details")
	} else {
		add("git", nil, p)
	}
	cfg, ok, err := workspaceConfig(ws)
	if err == nil && !ok {
		err = fmt.Errorf("%s is not set up: run `tupley init`", ws)
	}
	configured := add("workspace", err, ws)
	if configured {
		agent, err := a.agent(cfg.Agent)
		detail := ""
		if err == nil {
			detail = agent.Name()
			if hooked := hookAgents(cfg); len(hooked) > 0 {
				detail += ", hook installed for " + strings.Join(hooked, " and ")
			} else if agent.Name() != GenericAgent {
				detail += ", hook not installed"
			}
		}
		add("agent", err, detail)
		if last := config.LoadSaveError(ws); last != nil {
			add("last save", fmt.Errorf("%s: %s", last.At.Local().Format("2006-01-02 15:04:05"), last.Message), "")
		}
	}
	t, err := a.target(root, cfg)
	if !add("storage", err, func() string {
		if err != nil {
			return ""
		}
		return rootString(t)
	}()) {
		return out
	}
	if a.isLocalStore(t) {
		disk, _ := StoreElsewhere()
		add("store location", nil, "in your home directory; if that is deleted or its disk fails, the steps are gone too. "+
			"To store new steps elsewhere: "+disk)
	}

	// Where to try a write: in the session if there is one, else in the root.
	var st meta.Store
	var s *session
	if cfg.Session != "" {
		s, err = a.open(ctx, t, cfg.Session, cfg.Passphrase, "rw", cloud.PurposeRead)
		if !add("session access", err, cfg.Session) {
			return out
		}
		st = s.meta.Store
	} else if t.cloud != nil {
		_, err := t.cloud.ListSessions(ctx)
		add("cloud API key", err, "accepted")
		return out
	} else if st, err = meta.OpenStore(ctx, t.loc); err != nil {
		add("write access", err, "")
		return out
	}
	if !add("write access", probeWrite(ctx, st), "conditional writes work") || s == nil {
		return out
	}
	eng, err := a.engine(ctx, s, engine.Config{ReadOnly: true})
	if add("passphrase", err, "opens the repository") {
		eng.Close(ctx)
	}
	return out
}

// probeWrite writes a small file and checks that the storage enforces the
// conditional write that protects the head. The file stays: credentials may not
// allow deleting it.
func probeWrite(ctx context.Context, st meta.Store) error {
	const key = "doctor.json"
	_, version, err := st.Get(ctx, key)
	if err != nil && !errors.Is(err, meta.ErrNotFound) {
		return err
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.PutIf(ctx, key, []byte(`{"checkedAt":"`+stamp+`"}`), version); err != nil {
		return err
	}
	_, err = st.PutIf(ctx, key, []byte(`{"checkedAt":"`+stamp+`","second":true}`), "")
	if err == nil {
		return errors.New("the storage ignores conditional writes, so two writers could overwrite each other; use a service that supports If-None-Match")
	}
	if !errors.Is(err, meta.ErrConflict) {
		return err
	}
	return nil
}
