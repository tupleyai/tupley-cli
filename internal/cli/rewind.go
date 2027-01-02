package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tupleyai/tupley-cli/internal/app"
	"github.com/tupleyai/tupley-cli/internal/engine"
)

func (r *runner) undoCmd() *cobra.Command {
	return r.rewindFlags(&cobra.Command{
		Use: "undo", Short: "Take back the last tool call: files and conversation", Args: cobra.NoArgs,
		Long: `Take back the last tool call: files and conversation.

The current state is saved first, so an undo can be undone. Run it again to go
further back. Ignored files (node_modules, .tupleyignore) are not touched, and
neither are secret files such as .env unless the steps have them (they do in
~/.tupley/store, or with "tupley init --include-secrets"). Effects outside this
directory are not undone: pushed commits, API calls, database writes, running
processes.`,
	}, func([]string) (int, error) { return 0, nil })
}

func (r *runner) rewindCmd() *cobra.Command {
	return r.rewindFlags(&cobra.Command{
		Use: "rewind <step>", Short: "Go back to a step in place: files and conversation", Args: cobra.ExactArgs(1),
		Long: `Go back to a step in place: files and conversation are as they were right after
it. "tupley log" lists the steps.

The current state is saved first, so a rewind can be undone. Ignored files
(node_modules, .tupleyignore) are not touched, and neither are secret files such
as .env unless the steps have them (they do in ~/.tupley/store, or with "tupley
init --include-secrets"). Effects outside this directory are not undone: pushed
commits, API calls, database writes, running processes.`,
	}, func(args []string) (int, error) {
		n, err := strconv.Atoi(args[0])
		if err != nil || n < 1 {
			return 0, fmt.Errorf("%q is not a step number; see `tupley log`", args[0])
		}
		return n, nil
	})
}

func (r *runner) rewindFlags(c *cobra.Command, step func([]string) (int, error)) *cobra.Command {
	var o app.RewindOptions
	c.Flags().BoolVar(&o.FilesOnly, "files-only", false, "leave the agent's conversation as it is")
	c.Flags().BoolVar(&o.MoveHead, "move-head", false, "in a linked git worktree, also move HEAD to the commit of the step (git reset: the files are not touched)")
	c.Flags().BoolVar(&o.DryRun, "dry-run", false, "only show what would change")
	c.Flags().BoolVarP(&o.Yes, "yes", "y", false, "do not ask")
	c.RunE = func(c *cobra.Command, args []string) (err error) {
		if o.Step, err = step(args); err != nil {
			return err
		}
		if o.Workspace, err = r.workspace(); err != nil {
			return err
		}
		if o.TupleyBin, err = tupleyBin(); err != nil {
			return err
		}
		if r.json && !o.Yes && !o.DryRun {
			return errors.New("--json needs --yes or --dry-run")
		}
		in := bufio.NewReader(r.in)
		ask := func(question string) (bool, error) {
			fmt.Fprint(r.out, question+" [y/N] ")
			line, err := in.ReadString('\n')
			if err != nil && line == "" {
				fmt.Fprintln(r.out)
				if err == io.EOF {
					return false, errors.New("no answer, so nothing was changed; pass --yes to skip the question")
				}
				return false, err
			}
			line = strings.ToLower(strings.TrimSpace(line))
			return line == "y" || line == "yes", nil
		}
		o.Confirm = func(p app.RewindResult) (bool, error) {
			r.printPlan(p, o.MoveHead)
			return ask("Continue?")
		}
		o.ConfirmPushed = func(p app.Pushed) (bool, error) {
			return ask(fmt.Sprintf("Move HEAD too, although %s? If not, only the files go back.", pushedText(p)))
		}
		res, err := r.app.Rewind(c.Context(), o)
		if err != nil {
			return err
		}
		if r.json {
			return r.print(res)
		}
		if res.DryRun {
			r.printPlan(res, o.MoveHead)
			fmt.Fprintln(r.out, "dry run: nothing was changed")
			return nil
		}
		what := fmt.Sprintf("conversation at step %d", res.Step)
		switch {
		case o.FilesOnly:
			what = "conversation left as it is"
		case !res.Conversation:
			what = "no conversation"
		case res.AgentSessionID != "" && !res.ConversationComplete:
			what = fmt.Sprintf("conversation just before step %d", res.Step)
		}
		fmt.Fprintf(r.out, "rewound to step %d: %s changed, %s\n", res.Step, count(len(res.Changes), "file"), what)
		if len(res.Changes) > 0 {
			fmt.Fprintf(r.out, "  %s\n", changed(res.Changes, 3))
		}
		r.printNotes(res)
		r.printGit(res, o.MoveHead)
		fmt.Fprintf(r.out, "saved as step %d; to get back what you had: tupley rewind %d\n", res.NewStep, res.SavedStep)
		for _, cmd := range res.InstallCommands {
			fmt.Fprintf(r.out, "the lockfiles changed; install dependencies with: %s\n", app.ShellQuote(cmd))
		}
		if len(res.ResumeCommand) > 0 {
			fmt.Fprintf(r.out, "resume the agent with:\n  %s\n", app.ShellQuote(res.ResumeCommand))
		}
		return nil
	}
	return c
}

func (r *runner) printPlan(p app.RewindResult, moveHead bool) {
	if u := p.Undone; u != nil {
		tool := u.ToolName
		if tool == "" {
			tool = u.Trigger
		}
		fmt.Fprintf(r.out, "undo step %d (%s, %s ago): back to step %d\n", u.Step, tool, age(time.Since(u.CreatedAt)), p.Step)
	} else {
		fmt.Fprintf(r.out, "back to step %d of %d\n", p.Step, p.HeadStep)
	}
	names := map[string]string{engine.Added: "bring back", engine.Modified: "change back", engine.Deleted: "delete"}
	for i, c := range p.Changes {
		if i == 20 {
			fmt.Fprintf(r.out, "  and %d more\n", len(p.Changes)-i)
			break
		}
		fmt.Fprintf(r.out, "  %-12s %s\n", names[c.Kind], c.Path)
	}
	if len(p.Changes) == 0 {
		fmt.Fprintln(r.out, "  no files change")
	}
	if p.Conversation {
		fmt.Fprintf(r.out, "  the %s conversation goes back too\n", p.Agent)
	}
	r.printNotes(p)
	if g := p.Git; g != nil {
		switch {
		case !moveHead:
			fmt.Fprintf(r.out, "  git: HEAD stays at %s; this is a linked worktree, so only the files go back (--move-head moves it too)\n", commit(g.Head, g.Subject))
		case g.NotMoved != "":
			fmt.Fprintf(r.out, "  git: HEAD stays at %s: %s\n", commit(g.Head, g.Subject), g.NotMoved)
		default:
			fmt.Fprintf(r.out, "  git: HEAD moves from %s to %s\n", commit(g.Head, g.Subject), short(g.StepHead))
			if g.Pushed != nil {
				fmt.Fprintf(r.out, `    careful: %s. Moving HEAD does not take it back there; your branch
    and the remote one then differ, and git refuses the next push. To take a pushed commit back,
    add one that reverses it: answer no and run
      git revert --no-edit %s..%s
`, pushedText(*g.Pushed), short(g.StepHead), short(g.Head))
			}
		}
	}
}

func pushedText(p app.Pushed) string {
	where := p.Branch
	if where == "" {
		where = "a remote branch"
	}
	if p.Count == 1 {
		return fmt.Sprintf("%s is already on %s", commit(p.Commit, p.Subject), where)
	}
	return fmt.Sprintf("%s, up to %s, are already on %s", count(p.Count, "commit"), commit(p.Commit, p.Subject), where)
}

// printGit says where HEAD is after a rewind, if it is not where the step had it.
func (r *runner) printGit(p app.RewindResult, moveHead bool) {
	g := p.Git
	if g == nil {
		return
	}
	if g.Moved {
		fmt.Fprintf(r.out, "git: HEAD moved from %s to %s; the files were not touched, and the old commit is in the reflog\n", short(g.From), commit(g.Head, g.Subject))
		return
	}
	if g.Ahead > 0 && g.Behind == 0 {
		is := "is"
		if g.Ahead > 1 {
			is = "are"
		}
		fmt.Fprintf(r.out, "git: %s made after step %d %s still there; HEAD is at %s\n", count(g.Ahead, "commit"), p.Step, is, commit(g.Head, g.Subject))
	} else if g.StepHead == "" {
		fmt.Fprintf(r.out, "git: HEAD is at %s; step %d was saved before the first commit\n", commit(g.Head, g.Subject), p.Step)
	} else {
		fmt.Fprintf(r.out, "git: HEAD is at %s, and step %d was saved at %s\n", commit(g.Head, g.Subject), p.Step, short(g.StepHead))
	}
	why := "the git history is not part of the step"
	if g.Linked {
		why = "the history of a linked worktree is kept outside this directory"
	}
	switch {
	case g.NotMoved != "":
		fmt.Fprintf(r.out, "  HEAD was left alone: %s\n", g.NotMoved)
		if g.Pushed != nil {
			r.printPushed(*g)
		}
	case g.StepHead == "":
		fmt.Fprintf(r.out, "  only the files went back: %s\n", why)
	case moveHead:
	case g.Pushed != nil:
		fmt.Fprintf(r.out, "  only the files went back: %s\n", why)
		r.printPushed(*g)
	default:
		fmt.Fprintf(r.out, "  only the files went back: %s. To move HEAD too: git reset %s (or pass --move-head next time)\n", why, short(g.StepHead))
	}
}

// printPushed says how to go on after the files went back and pushed commits stayed.
func (r *runner) printPushed(g app.GitState) {
	fmt.Fprintf(r.out, `  %s. The files are already as they were before, so to take it back
  there too, commit them and push; that is what git revert does. To leave the commits
  behind on this branch anyway: git reset %s
`, pushedText(*g.Pushed), short(g.StepHead))
}

func short(id string) string {
	if len(id) > 7 {
		return id[:7]
	}
	return id
}

func commit(id, subject string) string {
	if subject == "" {
		return short(id)
	}
	if r := []rune(subject); len(r) > 60 {
		subject = string(r[:57]) + "..."
	}
	return short(id) + " " + strconv.Quote(subject)
}

func (r *runner) printNotes(p app.RewindResult) {
	if len(p.Kept) > 0 {
		fmt.Fprintf(r.out, "left alone, because Tupley does not save them now: %s\n", brief(p.Kept))
	}
	r.printNotWritten(r.out, p.NotWritten, p.Step)
	if len(p.SecretsMissing) > 0 {
		fmt.Fprintf(r.out, "not brought back, because step %d did not save secret files: %s\n", p.Step, brief(p.SecretsMissing))
		fmt.Fprintln(r.out, "  to save them from now on: tupley init --include-secrets")
	} else if len(p.SecretsNotSaved) > 0 {
		fmt.Fprintf(r.out, "as they are now, because step %d did not save secret files: %s\n", p.Step, brief(p.SecretsNotSaved))
	}
	for _, n := range p.Notes {
		fmt.Fprintln(r.out, "note: "+n)
	}
}

func count(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

// changed names the first files. Those of .git come last: they change with every
// commit and say little.
func changed(changes []engine.Change, limit int) string {
	var names, git []string
	for _, c := range changes {
		if strings.HasPrefix(c.Path, ".git/") {
			git = append(git, c.Path)
		} else {
			names = append(names, c.Path)
		}
	}
	names = append(names, git...)
	if len(names) > limit {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:limit], ", "), len(names)-limit)
	}
	return strings.Join(names, ", ")
}
