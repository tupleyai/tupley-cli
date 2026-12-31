package cli

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tupleyai/tupley-cli/internal/app"
)

// largeStep is the size from which a manual save says how much it added.
const largeStep = 50 << 20

func (r *runner) sizeCmd() *cobra.Command {
	var o app.SizeOptions
	c := &cobra.Command{
		Use: "size", Short: "Show how much the steps add to the store, and for which paths", Args: cobra.NoArgs,
		Long: `Show how much the last steps added to the store, which paths were saved anew most
often, and which steps were the largest. For when the store grows and you do not know
why. Nothing is changed.

A path is listed with the size of each version that a step saved of it. The store
holds less than their sum: a part of a file that did not change is stored once, and
content is compressed. What a step really wrote is in "uploaded".`,
		RunE: func(c *cobra.Command, _ []string) (err error) {
			if o.Last < 0 {
				return errors.New("--last wants a positive number")
			}
			if o.Workspace, err = r.workspace(); err != nil {
				return err
			}
			v, err := r.app.Size(c.Context(), o)
			if err != nil {
				return err
			}
			if r.json {
				return r.print(v)
			}
			return r.printSize(v)
		},
	}
	c.Flags().IntVar(&o.Last, "last", 50, "look at the last N steps, 0 for all")
	return c
}

func (r *runner) printSize(v app.Size) error {
	steps := fmt.Sprintf("steps %d to %d", v.FromStep, v.ToStep)
	if v.FromStep == v.ToStep {
		steps = fmt.Sprintf("step %d", v.ToStep)
	}
	fmt.Fprintf(r.out, "session     %s\n", v.Session)
	if v.OnDisk != nil {
		fmt.Fprintf(r.out, "on disk     %s for all %s, in %s\n", size(*v.OnDisk), count(v.HeadStep, "step"), v.StoreDir)
	}
	fmt.Fprintf(r.out, "uploaded    %s in %s (files and the agent's conversation)\n", size(v.Uploaded), steps)
	r.printGaps(v.Unreadable)

	paths := func(title string, list []app.SizePath, dirs bool) error {
		if len(list) == 0 {
			return nil
		}
		fmt.Fprintf(r.out, "\n%s\n", title)
		w := r.table("  PATH", "SAVED", "LARGEST", "ALL VERSIONS")
		for _, p := range list {
			saved := count(p.Versions, "time")
			if dirs {
				saved = fmt.Sprintf("%s, %s", count(p.Files, "file"), count(p.Versions, "version"))
			}
			row(w, "  "+app.ShowPath(p.Path), saved, size(p.Largest), size(p.Bytes))
		}
		return w.Flush()
	}
	if err := paths("DIRECTORIES, by the size of what was saved of them", v.Directories, true); err != nil {
		return err
	}
	if err := paths("FILES, by the size of what was saved of them", v.Files, false); err != nil {
		return err
	}
	if len(v.Steps) > 0 && v.Steps[0].Uploaded > 0 {
		fmt.Fprintln(r.out, "\nLARGEST STEPS")
		for _, s := range v.Steps {
			if s.Uploaded == 0 {
				break
			}
			what := savedFor(app.Between{To: s.Step, Trigger: s.Trigger, ToolName: s.ToolName, Note: s.Note})
			line := fmt.Sprintf("  step %d  %s uploaded  (%s, %s ago)", s.Step, size(s.Uploaded), what, age(time.Since(s.At)))
			if len(s.Files) > 0 {
				names := make([]string, len(s.Files))
				for i, f := range s.Files {
					names[i] = app.ShowPath(f)
				}
				line += "  " + strings.Join(names, ", ")
			}
			fmt.Fprintln(r.out, line)
		}
	}
	fmt.Fprintln(r.out, `
"All versions" is the sum of the sizes of the versions. The store holds less: a part
of a file that did not change is stored once, and content is compressed.
To leave a path out of the next steps, add it to .tupleyignore (gitignore syntax),
for example a line with  dist/  . Steps that are saved keep what they have.`)
	return nil
}
