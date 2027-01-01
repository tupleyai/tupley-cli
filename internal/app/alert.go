package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/workspace"
)

// The alert is a line at the end of an agent's turn that names files which are gone
// and not in Git. It is on unless the workspace turned it off, and nothing leaves the
// machine. Only Claude Code and Codex can show it.

func showsAlerts(agent string) bool { return agent == "claude-code" || agent == "codex" }

// alertsShown reports whether a turn in this workspace can end with the line: it is
// on, and the hook of an agent that can show it is installed.
func alertsShown(cfg config.Workspace) bool {
	return cfg.AlertsOn() && slices.ContainsFunc(hookAgents(cfg), showsAlerts)
}

// CanAlert returns an error if an agent cannot show the line to its user. An empty name
// stands for the agent of the workspace.
func (a *App) CanAlert(ws, agent string) error {
	if agent == "" {
		cfg, _, err := config.LoadWorkspace(ws)
		if err != nil {
			return err
		}
		agent = cfg.Agent
	}
	if !showsAlerts(agent) {
		return fmt.Errorf("%s has no way to show an alert; only claude-code and codex do (--agent)", agent)
	}
	return nil
}

// SetAlerts turns the alert on or off for a workspace.
func (a *App) SetAlerts(ws string, on bool) error {
	cfg, ok, err := config.LoadWorkspace(ws)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s is not set up: run `tupley init`", ws)
	}
	was := cfg.AlertsOn()
	if cfg.Alerts != nil && was == on {
		return nil
	}
	cfg.Alerts = &on
	if was != on {
		_ = os.Remove(turnsFile(ws)) // where a turn began is only noted while this is on
	}
	return config.SaveWorkspace(ws, cfg)
}

// Build output goes and comes back all the time. Directories that are never saved,
// such as node_modules, do not even get here.
var (
	buildDirs = []string{"dist", "build", "out", "target", "coverage", "htmlcov", "tmp", ".next", ".nuxt", ".output", ".svelte-kit",
		".turbo", ".parcel-cache", ".pytest_cache", ".mypy_cache", ".ruff_cache"}
	buildSuffixes = []string{".log", ".tmp", ".pyc", ".o", ".obj", ".class", ".tsbuildinfo", ".swp", "~"}
)

func isBuildOutput(p string) bool {
	dirs := strings.Split(path.Dir(p), "/")
	return slices.ContainsFunc(dirs, func(d string) bool { return slices.Contains(buildDirs, d) }) ||
		slices.ContainsFunc(buildSuffixes, func(s string) bool { return strings.HasSuffix(p, s) })
}

// TurnAlert returns the line for the turn that just ended, or "" if there is nothing
// to say. Every file is named once, because the next turn starts from here.
func (a *App) TurnAlert(ctx context.Context, ws string, r Request) (string, error) {
	cfg, ok, err := workspaceConfig(ws)
	if err != nil || !ok || !cfg.AlertsOn() || r.AgentSessionID == "" {
		return "", err
	}
	unlock, err := lock(ctx, ws, true)
	if err != nil {
		return "", err
	}
	defer unlock()
	turns := loadTurns(ws)
	from := turns[r.AgentSessionID]
	if from == 0 { // nobody noted where it began
		if h, ok, _ := a.headStep(ctx, ws); ok {
			rememberTurn(ws, r.AgentSessionID, h)
		}
		return "", nil
	}
	v, err := a.Review(ctx, ReviewOptions{Workspace: ws, From: from})
	if err != nil {
		return "", err
	}
	rememberTurn(ws, r.AgentSessionID, v.HeadStep)
	var gone []ReviewFile
	for _, f := range v.Files {
		if f.State == StateGone && !f.Created && !isBuildOutput(f.Path) {
			gone = append(gone, f)
		}
	}
	if len(gone) == 0 {
		return "", nil
	}
	inGit, err := a.inGit(ctx, ws, v.FromStep)
	if err != nil {
		return "", err
	}
	if gone = slices.DeleteFunc(gone, func(f ReviewFile) bool { return inGit[f.Path] }); len(gone) == 0 {
		return "", nil
	}
	return alertLine(v, gone), nil
}

func alertLine(v Review, gone []ReviewFile) string {
	names := []string{}
	for _, f := range gone[:min(3, len(gone))] {
		names = append(names, ShowPath(f.Path))
	}
	list, what := strings.Join(names, ", "), "1 file that is"
	if n := len(gone); n > 1 {
		what = fmt.Sprintf("%d files that are", n)
		if n > len(names) {
			list += fmt.Sprintf(" and %d more", n-len(names))
		}
	}
	return fmt.Sprintf("Tupley: %s not in Git disappeared during this turn: %s. All changes: tupley review --from %d. Bring one back: %s",
		what, list, v.FromStep, ShellQuote([]string{"tupley", "recover", gone[0].Path, "--from", fmt.Sprint(gone[0].LastStep)}))
}

// inGit lists the files of the commit that was checked out at a step.
func (a *App) inGit(ctx context.Context, ws string, step int) (map[string]bool, error) {
	s, err := a.openRead(ctx, ws, "", config.Root{})
	if err != nil {
		return nil, err
	}
	rec, err := s.meta.Step(ctx, step)
	if err != nil || rec.Git == nil || rec.Git.Head == "" {
		return nil, err
	}
	out, err := workspace.Git(ctx, ws, false, "ls-tree", "-r", "-z", "--name-only", rec.Git.Head)
	if err != nil {
		return nil, fmt.Errorf("git ls-tree: %w", err)
	}
	files := map[string]bool{}
	for _, p := range strings.Split(out, "\x00") {
		files[p] = true
	}
	return files, nil
}

func (a *App) headStep(ctx context.Context, ws string) (int, bool, error) {
	s, err := a.openRead(ctx, ws, "", config.Root{})
	if err != nil {
		return 0, false, err
	}
	h, _, _, err := s.meta.Head(ctx)
	return h.Step, err == nil && h.Step > 0, err
}

// Where the current turn of each conversation began: agent session ID -> step.
func turnsFile(ws string) string { return filepath.Join(config.Dir(ws), "turns.json") }

func loadTurns(ws string) map[string]int {
	turns := map[string]int{}
	if b, err := os.ReadFile(turnsFile(ws)); err != nil || json.Unmarshal(b, &turns) != nil {
		return map[string]int{}
	}
	return turns
}

func rememberTurn(ws, session string, step int) {
	turns := loadTurns(ws)
	turns[session] = step
	for len(turns) > maxStarted { // drop the one that is furthest back
		oldest := ""
		for id, n := range turns {
			if oldest == "" || n < turns[oldest] {
				oldest = id
			}
		}
		delete(turns, oldest)
	}
	if b, err := json.Marshal(turns); err == nil {
		_ = replaceFile(turnsFile(ws), b)
	}
}
