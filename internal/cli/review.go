package cli

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tupleyai/tupley-cli/internal/app"
)

func (r *runner) reviewCmd() *cobra.Command {
	var o app.ReviewOptions
	since := ""
	c := &cobra.Command{
		Use: "review", Short: "Show which files disappeared, appeared and changed over the last steps", Args: cobra.NoArgs,
		Long: `Show which files disappeared, appeared and changed over the last steps, compared
with what is on disk now. For when something is missing and you do not know what.
Nothing is changed, and no file content is printed.

What happened "between step 2 and step 3" happened after step 2 was saved and before
step 3 was. The tool is the one that step 3 was saved for. That is not proof that it
made the change: an edit of your own in between looks the same.

To check that a cleanup stayed where it should, note the latest step before it and
name what it may touch:

  tupley review --from 12 --expect /logs/ --expect '*.tmp'

The patterns are those of a .gitignore file: /logs/ is the directory at the top,
logs/ one of that name anywhere, and '*.tmp' every file with that ending.

Files that changed and that no pattern names come first, and the exit status is 1
if there is one. It sees what the steps have: not a file that was made and deleted
again between two steps, not ignored paths, and nothing outside the workspace.`,
		RunE: func(c *cobra.Command, _ []string) (err error) {
			if o.Last < 0 || o.From < 0 || o.To < 0 {
				return errors.New("--last, --from and --to want a positive number")
			}
			if since != "" {
				if o.Since, err = parseSince(since, time.Now()); err != nil {
					return err
				}
			}
			if !c.Flags().Changed("last") && (since != "" || o.From > 0) {
				o.Last = 0
			}
			if o.Workspace, err = r.workspace(); err != nil {
				return err
			}
			v, err := r.app.Review(c.Context(), o)
			if err != nil {
				return err
			}
			if r.json {
				err = r.print(v)
			} else {
				r.printReview(v)
			}
			if err == nil && v.Outside != nil && *v.Outside > 0 {
				return errOutside{*v.Outside}
			}
			return err
		},
	}
	c.Flags().StringArrayVar(&o.Expect, "expect", nil, "a path that may have changed, as in .gitignore: /logs/ or '*.log' (repeatable). Every other file that changed comes first, and the exit status is 1 if there is one")
	c.Flags().IntVar(&o.Last, "last", 50, "look at the last N steps, 0 for all")
	c.Flags().StringVar(&since, "since", "", "look at steps saved since then: 90m, 36h, 2d, 2026-12-27 or \"2026-12-27 14:00\"")
	c.Flags().IntVar(&o.From, "from", 0, "look at what changed after this step")
	c.Flags().IntVar(&o.To, "to", 0, "look at what changed up to this step (default: now)")
	return c
}

func parseSince(s string, now time.Time) (time.Time, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		if days, err := strconv.Atoi(n); err == nil && days >= 0 {
			return now.AddDate(0, 0, -days), nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil && d >= 0 {
		return now.Add(-d), nil
	}
	for _, layout := range []string{"2006-01-02", "2006-01-02 15:04", "2006-01-02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("--since %q: want a time like 90m, 36h, 2d, 2026-12-27 or \"2026-12-27 14:00\"", s)
}

func (r *runner) printReview(v app.Review) {
	pick := func(state string, created bool) (out []app.ReviewFile) {
		for _, f := range v.Files {
			if f.State == state && f.Created == created {
				out = append(out, f)
			}
		}
		return out
	}
	both := func(state string) []app.ReviewFile { return append(pick(state, false), pick(state, true)...) }

	end := fmt.Sprintf("step %d", v.ToStep)
	if v.Unsaved {
		end = fmt.Sprintf("now (the latest step is %d, saved %s ago)", v.ToStep, age(time.Since(v.ToAt)))
	}
	fmt.Fprintf(r.out, "from step %d (saved %s ago) to %s\n", v.FromStep, age(time.Since(v.FromAt)), end)
	r.printGaps(v.Unreadable)
	r.printOutside(v)

	gone := pick(app.StateGone, false)
	if len(gone) == 0 {
		but := ""
		if v.Incomplete {
			but = ", as far as the steps can be read"
		}
		fmt.Fprintf(r.out, "\nNothing that was there at step %d is gone%s.\n", v.FromStep, but)
	} else {
		fmt.Fprintf(r.out, "\nGONE: %s that step %d has and that %s not there now\n", count(len(gone), "file"), v.FromStep, isAre(len(gone)))
		r.printGone(v, gone)
	}
	if short := pick(app.StateGone, true); len(short) > 0 {
		fmt.Fprintf(r.out, "\nCREATED AND GONE AGAIN: %s\n", count(len(short), "file"))
		r.printGone(v, short)
	}
	if moved := both(app.StateMoved); len(moved) > 0 {
		fmt.Fprintln(r.out, "\nPOSSIBLY MOVED: the same content appeared under another name in the same step")
		r.lines(len(moved), func(i int) string {
			return fmt.Sprintf("%s -> %s, %s", app.ShowPath(moved[i].Path), app.ShowPath(moved[i].MovedTo), when(moved[i].LastStep, moved[i].DeletedIn))
		})
	}
	if back := both(app.StateBack); len(back) > 0 {
		fmt.Fprintln(r.out, "\nDELETED, BUT THERE AGAIN:")
		r.lines(len(back), func(i int) string {
			f := back[i]
			again := "there again now"
			if f.BackIn > 0 {
				again = fmt.Sprintf("there again in step %d", f.BackIn)
			}
			if f.SameContent != nil {
				again += map[bool]string{true: " with the same content", false: " with other content"}[*f.SameContent]
			}
			return fmt.Sprintf("%s: deleted %s, %s", app.ShowPath(f.Path), when(f.LastStep, f.DeletedIn), again)
		})
	}
	if fresh := both(app.StateNew); len(fresh) > 0 {
		fmt.Fprintf(r.out, "\nNEW: %s\n", count(len(fresh), "file"))
		var paths []string
		first := map[string]int{}
		for _, f := range fresh {
			paths = append(paths, f.Path)
			first[f.Path] = f.FirstStep
		}
		lines := folded(paths)
		r.lines(len(lines), func(i int) string {
			n, ok := first[lines[i].path]
			switch {
			case !ok:
				return "A " + lines[i].String()
			case n == 0:
				return "A " + lines[i].String() + "  not in a step yet"
			}
			return fmt.Sprintf("A %s  since step %d", lines[i], n)
		})
	}
	if changed := both(app.StateChanged); len(changed) > 0 {
		slices.SortStableFunc(changed, func(a, b app.ReviewFile) int { return b.Changed - a.Changed })
		fmt.Fprintf(r.out, "\nCHANGED: %s\n", count(len(changed), "file"))
		r.lines(len(changed), func(i int) string {
			return fmt.Sprintf("M %s  %s", app.ShowPath(changed[i].Path), count(changed[i].Changed, "time"))
		})
	}
	if out := both(app.StateNotSaved); len(out) > 0 {
		fmt.Fprintln(r.out, "\nNOT IN ALL STEPS, because of the ignore rules or the setting for secret files:")
		r.lines(len(out), func(i int) string {
			if out[i].OnDisk {
				return app.ShowPath(out[i].Path) + "  there now"
			}
			if out[i].LastStep > 0 {
				return fmt.Sprintf("%s  not there now; the last step that has it is %d", app.ShowPath(out[i].Path), out[i].LastStep)
			}
			return app.ShowPath(out[i].Path) + "  not there now"
		})
	}
	git := 0
	for _, g := range v.Groups {
		if g.GitFiles > 0 {
			git++
		}
	}
	fmt.Fprintln(r.out)
	if git > 0 {
		fmt.Fprintf(r.out, "Files of git itself (.git) changed in %s; they are not listed.\n", count(git, "step"))
	}
	fmt.Fprintln(r.out, "A tool named here is the one the step was saved for. It is not proof that it made\nthe change: your own edits between two steps look the same.")
	if len(v.Files) > 0 {
		fmt.Fprintln(r.out, "More about one file: tupley history --path <path>")
	}
}

// errOutside ends `tupley review --expect` when a file changed that no pattern names.
type errOutside struct{ files int }

func (e errOutside) Error() string {
	return fmt.Sprintf("%s changed outside of --expect", count(e.files, "file"))
}

// printOutside puts the files that --expect does not name before everything else.
func (r *runner) printOutside(v app.Review) {
	if v.Outside == nil {
		return
	}
	fmt.Fprintf(r.out, "\nEXPECTED TO CHANGE: %s\n", strings.Join(v.Expect, "  "))
	git := slices.ContainsFunc(v.Groups, func(g app.ReviewGroup) bool { return g.GitFiles > 0 })
	if *v.Outside == 0 {
		but := ""
		if v.Incomplete {
			but += ", as far as the steps can be read"
		}
		if git {
			but += ", apart from files of git itself"
		}
		fmt.Fprintf(r.out, "Nothing else changed%s.\n", but)
		return
	}
	var out []app.ReviewFile
	for _, f := range v.Files {
		if f.Outside {
			out = append(out, f)
		}
	}
	rank := map[string]int{app.StateGone: 0, app.StateMoved: 1, app.StateChanged: 2, app.StateNew: 3, app.StateBack: 4}
	slices.SortStableFunc(out, func(a, b app.ReviewFile) int { return rank[a.State] - rank[b.State] })
	fmt.Fprintf(r.out, "OUTSIDE OF THAT: %s changed\n", count(len(out), "file"))
	r.lines(len(out), func(i int) string {
		f := out[i]
		p := app.ShowPath(f.Path)
		switch f.State {
		case app.StateGone:
			return fmt.Sprintf("D %s  gone %s", p, when(f.LastStep, f.DeletedIn))
		case app.StateMoved:
			return fmt.Sprintf("D %s  possibly moved to %s, %s", p, app.ShowPath(f.MovedTo), when(f.LastStep, f.DeletedIn))
		case app.StateNew:
			if f.FirstStep == 0 {
				return fmt.Sprintf("A %s  new, not in a step yet", p)
			}
			return fmt.Sprintf("A %s  new since step %d", p, f.FirstStep)
		case app.StateBack:
			return fmt.Sprintf("  %s  deleted %s and there again", p, when(f.LastStep, f.DeletedIn))
		}
		if f.FirstStep == 0 {
			return fmt.Sprintf("M %s  changed, not in a step yet", p)
		}
		return fmt.Sprintf("M %s  changed %s, first in step %d", p, count(max(f.Changed, 1), "time"), f.FirstStep)
	})
	if git {
		fmt.Fprintln(r.out, "  and files of git itself")
	}
	fmt.Fprintln(r.out, "The lists below have every file, those that were expected too.")
}

// printGone lists files by the step in which they were gone, with the rest of what
// changed there: what was done together often belongs together.
func (r *runner) printGone(v app.Review, gone []app.ReviewFile) {
	type key struct{ last, in int }
	byStep := map[key][]string{}
	var keys []key
	for _, f := range gone {
		k := key{f.LastStep, f.DeletedIn}
		if byStep[k] == nil {
			keys = append(keys, k)
		}
		byStep[k] = append(byStep[k], f.Path)
	}
	slices.SortFunc(keys, func(a, b key) int { return a.last - b.last })
	hidden := 0
	for i, k := range keys {
		if i >= maxShown/2 {
			hidden += len(byStep[k])
			continue
		}
		title := when(k.last, k.in)
		var with app.ReviewGroup
		for _, g := range v.Groups {
			if g.From == k.last && g.To == k.in {
				with, title = g, where(g.Between)
			}
		}
		fmt.Fprintf(r.out, "  %s\n", title)
		paths := byStep[k]
		lines := folded(paths)
		for j, l := range lines {
			if j == maxShown {
				fmt.Fprintf(r.out, "    and %d more (--json lists all)\n", len(lines)-j)
				break
			}
			fmt.Fprintf(r.out, "    D %s\n", l)
		}
		var rest []app.FileChange
		for _, c := range with.Changes {
			if !slices.Contains(paths, c.Path) {
				rest = append(rest, c)
			}
		}
		r.printChanges("    also between these steps", rest, 0, 8)
		fmt.Fprintf(r.out, "    look at it: %s\n", recoverCommand(paths[0], k.last, "", false))
	}
	if hidden > 0 {
		fmt.Fprintf(r.out, "  and %s in %s (--json lists all; --from and --to narrow it down)\n", count(hidden, "file"), count(len(keys)-maxShown/2, "other step"))
	}
}

// lines prints up to maxShown lines.
func (r *runner) lines(n int, line func(i int) string) {
	for i := range min(n, maxShown) {
		fmt.Fprintf(r.out, "  %s\n", line(i))
	}
	if n > maxShown {
		fmt.Fprintf(r.out, "  and %d more (--json lists all)\n", n-maxShown)
	}
}

func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

func when(from, to int) string {
	if to == 0 {
		return fmt.Sprintf("after step %d", from)
	}
	return fmt.Sprintf("between step %d and step %d", from, to)
}

// fold is a file, or a directory that stands for several.
type fold struct {
	path  string
	files int // 0 for a file
}

func (f fold) String() string {
	if f.files == 0 {
		return app.ShowPath(f.path)
	}
	return fmt.Sprintf("%s (%d files)", app.ShowPath(f.path+"/"), f.files)
}

// folded shortens a long list: a directory at the top with many of the files becomes
// one line. Single files stay, since the one that matters is often among them.
func folded(paths []string) []fold {
	const long, many = 10, 5
	tops := map[string][]string{}
	if len(paths) > long {
		for _, p := range paths {
			if top, _, ok := strings.Cut(p, "/"); ok {
				tops[top] = append(tops[top], p)
			}
		}
	}
	var out []fold
	done := map[string]bool{}
	for _, p := range paths {
		top, _, _ := strings.Cut(p, "/")
		if len(tops[top]) < many {
			out = append(out, fold{p, 0})
			continue
		}
		if done[top] {
			continue
		}
		done[top] = true
		dir := path.Dir(tops[top][0])
		for _, q := range tops[top] {
			for !strings.HasPrefix(q, dir+"/") {
				dir = path.Dir(dir)
			}
		}
		out = append(out, fold{dir, len(tops[top])})
	}
	slices.SortStableFunc(out, func(a, b fold) int { return min(a.files, 1) - min(b.files, 1) })
	return out
}
