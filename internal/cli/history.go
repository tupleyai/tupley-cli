package cli

import (
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/tupleyai/tupley-cli/internal/app"
	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

// maxShown is how many files of one list the text output names. --json has all.
const maxShown = 20

func (r *runner) historyCmd() *cobra.Command {
	file, limit := "", 0
	c := &cobra.Command{
		Use: "history --path <path>", Short: "Show between which steps one file changed or disappeared", Args: cobra.NoArgs,
		Long: `Show between which steps one file changed or disappeared, and what else changed
between the same steps. The path is relative to the workspace. Nothing is changed,
and the content of the file is never printed.

A change "between step 2 and step 3" happened after step 2 was saved and before step
3 was. The tool is the one that step 3 was saved for. That is not proof that it made
the change: an edit of your own in between looks the same.`,
		RunE: func(c *cobra.Command, _ []string) error {
			if file == "" {
				return errors.New("which file? Use --path")
			}
			ws, err := r.workspace()
			if err != nil {
				return err
			}
			h, err := r.app.History(c.Context(), ws, file)
			if err != nil {
				return err
			}
			if r.json {
				return r.print(h)
			}
			r.printHistory(h, limit)
			return nil
		},
	}
	c.Flags().StringVar(&file, "path", "", "the file, relative to the workspace")
	c.Flags().IntVar(&limit, "limit", 20, "number of changes to show, newest first, 0 for all (--json always has all)")
	return c
}

func (r *runner) printHistory(h app.History, limit int) {
	name := app.ShowPath(h.Path)
	disk := "it is not in the workspace now"
	if h.OnDisk {
		disk = "it is in the workspace now"
	}
	switch h.State {
	case app.FileSaved:
		fmt.Fprintf(r.out, "%s: step %d, the latest, has it; %s\n", name, h.LastStep, disk)
	case app.FileDeleted:
		fmt.Fprintf(r.out, "%s: deleted between step %d and step %d; %s\n", name, h.LastStep, h.Events[len(h.Events)-1].To, disk)
	case app.FileExcluded:
		if h.LastStep > 0 {
			fmt.Fprintf(r.out, "%s: not saved since step %d, because it is ignored or a secret file; %s\n", name, h.Events[len(h.Events)-1].To, disk)
		} else {
			fmt.Fprintf(r.out, "%s: never saved, because it is ignored or a secret file; %s\n", name, disk)
		}
	case app.FileNeverSaved:
		fmt.Fprintf(r.out, "%s: no step has it, and no rule leaves it out: it was not there when a step was saved; %s\n", name, disk)
	default:
		fmt.Fprintf(r.out, "%s: not known, because some steps cannot be read; %s\n", name, disk)
	}
	if h.LastStep > 0 && !h.OnDisk {
		fmt.Fprintf(r.out, "  the last step that has it is %d: %s\n", h.LastStep, recoverCommand(h.Path, h.LastStep, "", false))
	}
	if len(h.Similar) > 0 {
		fmt.Fprintln(r.out, "  did you mean:")
		for _, p := range h.Similar {
			fmt.Fprintf(r.out, "    %s\n", app.ShowPath(p))
		}
	}
	if h.LastStep == 0 && h.ForkedFrom != "" {
		fmt.Fprintf(r.out, "  this session was forked from %s, which may have it in an earlier step\n", h.ForkedFrom)
	}
	r.printGaps(h.Unreadable)

	first := 0
	if limit > 0 {
		first = max(0, len(h.Events)-limit)
	}
	for i := len(h.Events) - 1; i >= first; i-- {
		e := h.Events[i]
		fmt.Fprintf(r.out, "\n%-9s %s\n", kindWords[e.Kind], where(e.Between))
		if e.From > 0 { // everything is new in the first step
			r.printChanges("  also changed there", e.Others, e.GitFiles, 6)
		}
	}
	if first > 0 {
		fmt.Fprintf(r.out, "\nand %s before that (--limit 0 shows them)\n", count(first, "change"))
	}
}

var kindWords = map[string]string{
	engine.Added: "added", engine.Modified: "changed", engine.Deleted: "deleted",
	app.Excluded: "left out", app.Included: "included",
}

// where says when a change happened, and what the later step was saved for.
func where(b app.Between) string {
	if b.From == 0 && b.To > 0 {
		return fmt.Sprintf("in step %d, the first one (%s ago)", b.To, age(time.Since(b.At)))
	}
	if b.To == 0 {
		return fmt.Sprintf("after step %d, not in a step yet", b.From)
	}
	return fmt.Sprintf("between step %d and step %d (%s, %s ago)", b.From, b.To, savedFor(b), age(time.Since(b.At)))
}

// savedFor says what a step was saved for. It must not sound like the cause.
func savedFor(b app.Between) string {
	switch {
	case b.RewoundFrom > 0:
		return fmt.Sprintf("undo or rewind to step %d", b.RewoundFrom)
	case b.Note == meta.NoteBeforeRewind:
		return "saved before an undo or rewind"
	case b.Note == meta.NoteBeforeCall && b.ToolName != "":
		return "saved before a call of " + b.ToolName
	case b.Note == meta.NoteBeforeCall, b.Note == meta.NoteBeforePrompt:
		return "saved " + b.Note
	case b.Trigger == "stop":
		return "saved when the agent stopped"
	case b.Trigger == "tool" && b.Coalesced > 1:
		return fmt.Sprintf("%d tool calls, the last one %s", b.Coalesced, b.ToolName)
	case b.Trigger == "tool" && b.ToolName != "":
		return "tool: " + b.ToolName
	case b.Trigger == "tool":
		return "a tool call"
	}
	return "saved by hand"
}

func (r *runner) printGaps(gaps []app.Gap) {
	if len(gaps) == 0 {
		return
	}
	fmt.Fprintf(r.out, "INCOMPLETE: %s cannot be read, so changes may be missing here:\n", count(len(gaps), "step"))
	for i, g := range gaps {
		if i == 5 {
			fmt.Fprintf(r.out, "  and %d more\n", len(gaps)-i)
			break
		}
		fmt.Fprintf(r.out, "  %s\n", g.Reason)
	}
}

// marks are the signs of `tupley diff`.
var marks = map[string]string{engine.Added: "A", engine.Modified: "M", engine.Deleted: "D", app.Excluded: "x", app.Included: "i"}

// printChanges lists files: deleted ones first, then new ones.
func (r *runner) printChanges(title string, changes []app.FileChange, git, limit int) {
	if len(changes) == 0 && git == 0 {
		return
	}
	fmt.Fprintln(r.out, title+":")
	shown := 0
	for _, kind := range []string{engine.Deleted, engine.Added, engine.Modified, app.Excluded, app.Included} {
		for _, c := range changes {
			if c.Kind == kind && shown < limit {
				fmt.Fprintf(r.out, "    %s %s\n", marks[kind], app.ShowPath(c.Path))
				shown++
			}
		}
	}
	if n := len(changes) - shown; n > 0 {
		fmt.Fprintf(r.out, "    and %d more (--json lists all)\n", n)
	}
	if git > 0 {
		fmt.Fprintf(r.out, "    %s of git itself, in .git\n", count(git, "file"))
	}
}
