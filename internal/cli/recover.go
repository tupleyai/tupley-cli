package cli

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tupleyai/tupley-cli/internal/app"
)

func (r *runner) recoverCmd() *cobra.Command {
	var o app.RecoverOptions
	c := &cobra.Command{
		Use: "recover <path>", Short: "Bring back one file from a step, and nothing else", Args: cobra.ExactArgs(1),
		Long: `Bring back one file from a step, and nothing else.

Without --apply it only says what it would do. The path is relative to the
workspace, as "tupley review" and "tupley history" print it. Without --from the
file comes from the last step that has it.

It never replaces anything: if there is something at the path, it stops, and --to
puts the copy somewhere else in the workspace. The other files, the git HEAD and
index and the agent's conversation stay as they are, so the agent still remembers
the file as it was; the command prints a text that you can give it.`,
		RunE: func(c *cobra.Command, args []string) (err error) {
			o.Path = args[0]
			if c.Flags().Changed("from") && o.From < 1 {
				return errors.New("--from wants the number of a step; see `tupley log`")
			}
			if o.Workspace, err = r.workspace(); err != nil {
				return err
			}
			res, err := r.app.Recover(c.Context(), o)
			if err != nil {
				return err
			}
			if r.json {
				return r.print(res)
			}
			what := fmt.Sprintf("%s from step %d (saved %s ago): %s, mode %s", app.ShowPath(res.Path), res.Step, age(time.Since(res.StepAt)), size(res.Size), res.Mode)
			if res.Written {
				fmt.Fprintf(r.out, "brought back %s\n", what)
				if res.To != res.Path {
					fmt.Fprintf(r.out, "  written to %s\n", app.ShowPath(res.To))
				}
				fmt.Fprintf(r.out, `Nothing else was changed. The agent's conversation still has the old state; to tell
the agent, paste this:

  %s

An undo now goes back to before the last tool call. If this file was missing then, undo
deletes it again; the list it shows before it asks says so. Once Claude Code or Codex has
made another call, undoing that call keeps the file.
`, res.AgentPrompt)
				return nil
			}
			fmt.Fprintln(r.out, what)
			switch {
			case res.SameContent:
				fmt.Fprintf(r.out, "  to            %s, which exists now and is the same: there is nothing to do\n", app.ShowPath(res.To))
			case res.Exists:
				fmt.Fprintf(r.out, "  to            %s, which exists now and is different: recover does not replace it\n", app.ShowPath(res.To))
			default:
				fmt.Fprintf(r.out, "  to            %s, which does not exist now\n", app.ShowPath(res.To))
			}
			if len(res.NewDirs) > 0 {
				fmt.Fprintf(r.out, "  new directory %s\n", app.ShowPath(res.NewDirs[len(res.NewDirs)-1]))
			}
			fmt.Fprintln(r.out, "  not changed   all other files, the git HEAD and index, the agent's conversation")
			fmt.Fprintln(r.out, "This was a preview: nothing was written.")
			if res.Exists {
				if !res.SameContent {
					fmt.Fprintf(r.out, "To get the old version next to it:\n  %s\n", recoverCommand(res.Path, res.Step, res.To+".step"+strconv.Itoa(res.Step), true))
				}
				return nil
			}
			to := ""
			if res.To != res.Path {
				to = res.To
			}
			fmt.Fprintf(r.out, "To write the file:\n  %s\n", recoverCommand(res.Path, res.Step, to, true))
			return nil
		},
	}
	c.Flags().IntVar(&o.From, "from", 0, "step to take the file from (default: the last one that has it)")
	c.Flags().StringVar(&o.To, "to", "", "write it to this path of the workspace instead")
	c.Flags().BoolVar(&o.Apply, "apply", false, "write the file; without it nothing is changed")
	return c
}

func recoverCommand(path string, step int, to string, apply bool) string {
	argv := []string{"tupley", "recover"}
	if strings.HasPrefix(path, "-") {
		path = "./" + path
	}
	argv = append(argv, path, "--from", strconv.Itoa(step))
	if to != "" {
		argv = append(argv, "--to", to)
	}
	if apply {
		argv = append(argv, "--apply")
	}
	return app.ShellQuote(argv)
}
