package app

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/tupleyai/tupley-cli/internal/meta"
	"github.com/tupleyai/tupley-cli/internal/workspace"
)

// GitState is reported by a rewind when HEAD is not where it was at the step. That
// happens when the history is kept outside the workspace, as in a linked worktree:
// the files go back and the commits stay.
type GitState struct {
	Head     string `json:"head"`     // where HEAD is
	Subject  string `json:"subject"`  // the first line of that commit
	Branch   string `json:"branch"`   // empty if HEAD is detached
	StepHead string `json:"stepHead"` // where HEAD was when the step was saved; empty before the first commit
	Ahead    int    `json:"ahead"`    // commits that HEAD has and the step did not
	Behind   int    `json:"behind"`   // commits that the step had and HEAD does not
	Linked   bool   `json:"linked"`   // .git is a pointer: a linked worktree or a submodule
	// Moved is true if --move-head put HEAD at StepHead, and From is where it was.
	// NotMoved says why it was left alone.
	Moved    bool   `json:"moved"`
	From     string `json:"from,omitempty"`
	NotMoved string `json:"notMoved,omitempty"`
}

// gitState compares HEAD in ws with the one recorded in step. It returns nil if they
// agree or if either is unknown.
func gitState(ctx context.Context, ws string, step meta.Step) *GitState {
	if step.Git == nil {
		return nil
	}
	now := workspace.GitInfo(ctx, ws)
	if now == nil || now.Head == "" || now.Head == step.Git.Head {
		return nil
	}
	g := &GitState{Head: now.Head, Branch: now.Branch, StepHead: step.Git.Head, Linked: workspace.LinkedGit(ws)}
	g.Subject, _ = workspace.Git(ctx, ws, false, "log", "-1", "--format=%s", now.Head)
	if g.StepHead != "" {
		if out, err := workspace.Git(ctx, ws, false, "rev-list", "--left-right", "--count", g.StepHead+"..."+g.Head); err == nil {
			if f := strings.Fields(out); len(f) == 2 {
				g.Behind, _ = strconv.Atoi(f[0])
				g.Ahead, _ = strconv.Atoi(f[1])
			}
		}
	}
	return g
}

// cannotMoveHead says why HEAD must stay, or "" if it may go to the commit of step.
func cannotMoveHead(ctx context.Context, ws string, g *GitState, step meta.Step) string {
	switch {
	case g.StepHead == "":
		return "the step was saved before the first commit"
	case g.Branch != step.Git.Branch:
		return fmt.Sprintf("the step was saved on %s and this is %s", branchName(step.Git.Branch), branchName(g.Branch))
	}
	if _, err := workspace.Git(ctx, ws, false, "cat-file", "-e", g.StepHead+"^{commit}"); err != nil {
		return "the commit of the step is no longer in the repository"
	}
	return ""
}

func branchName(b string) string {
	if b == "" {
		return "a detached HEAD"
	}
	return "branch " + b
}

// moveHead puts HEAD and the index at the commit of step and leaves the files alone
// (git reset). The commits that HEAD had stay in the reflog.
func moveHead(ctx context.Context, ws string, g *GitState, step meta.Step) {
	if g.NotMoved = cannotMoveHead(ctx, ws, g, step); g.NotMoved != "" {
		return
	}
	if _, err := workspace.Git(ctx, ws, true, "reset", "--quiet", g.StepHead); err != nil {
		g.NotMoved = "git reset failed: " + err.Error()
		return
	}
	g.Moved, g.From = true, g.Head
	g.Head, g.Ahead, g.Behind = g.StepHead, 0, 0
	g.Subject, _ = workspace.Git(ctx, ws, false, "log", "-1", "--format=%s", g.Head)
}
