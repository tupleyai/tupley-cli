package app

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"time"

	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/engine"
)

// ReviewOptions are the flags of `tupley review`.
type ReviewOptions struct {
	Workspace string
	Last      int       // the last N steps; 0 means no limit
	From, To  int       // changes after step From, up to step To; 0 means no limit
	Since     time.Time // steps saved after this time; zero means no limit
	// Expect names the paths that may have changed, as patterns in the syntax of a
	// .gitignore file. With it, the review marks every other file that changed.
	Expect []string
}

// States of a file in a Review, from its changes in the range and what is on disk.
const (
	StateGone     = "gone"      // it was there, and is not now
	StateBack     = "back"      // it was deleted, and is there again
	StateMoved    = "moved"     // gone, but a file with its content appeared in the same step
	StateNew      = "new"       // it was not there before the range, and is now
	StateChanged  = "changed"   // it was there, and is now with other content or permissions
	StateNotSaved = "not-saved" // some steps leave it out, so they cannot tell
)

// ReviewFile is a file that changed in the range.
type ReviewFile struct {
	Path  string `json:"path"`
	State string `json:"state"`
	// Created says that the file was not there before the range.
	Created bool `json:"createdInRange"`
	Added   int  `json:"timesAdded"`
	Changed int  `json:"timesModified"`
	Deleted int  `json:"timesDeleted"`
	OnDisk  bool `json:"onDisk"`
	// LastStep is the last step that has a file which is gone; for one that is back,
	// the last before it was deleted. DeletedIn is the step after that, and BackIn the
	// one in which it was there again. 0 stands for "no step was saved since".
	LastStep  int   `json:"lastStep,omitempty"`
	DeletedIn int   `json:"deletedInStep,omitempty"`
	BackIn    int   `json:"backInStep,omitempty"`
	FirstStep int   `json:"firstChangedStep"`
	Size      int64 `json:"size,omitempty"` // when it was deleted
	// SameContent is set for a file that is back: does the step in which it came back
	// have the content it had before?
	SameContent *bool  `json:"sameContent,omitempty"`
	MovedTo     string `json:"possiblyMovedTo,omitempty"`
	// Outside is set with --expect, for a file that none of its patterns names.
	Outside bool `json:"outsideExpected,omitempty"`

	id   string // of the content when it was deleted
	last string // kind of the last change
}

// ReviewGroup holds the changes between two steps.
type ReviewGroup struct {
	Between
	Changes  []FileChange `json:"changes"`
	GitFiles int          `json:"gitFiles,omitempty"` // changes in .git, not listed
}

// Review sums up the changes to the files of a workspace over a range of steps.
type Review struct {
	Session   string `json:"session"`
	Workspace string `json:"workspace"`
	// The range: what changed after step FromStep was saved, up to step ToStep. FromStep
	// is where it starts, so its own changes are not part of it.
	FromStep int       `json:"fromStep"`
	ToStep   int       `json:"toStep"`
	HeadStep int       `json:"headStep"`
	FromAt   time.Time `json:"fromAt"`
	ToAt     time.Time `json:"toAt"`
	// Unsaved says that changes since the last step are part of it, as a group with
	// toStep 0.
	Unsaved    bool          `json:"unsavedIncluded"`
	Files      []ReviewFile  `json:"files"`
	Groups     []ReviewGroup `json:"groups"` // oldest first
	Incomplete bool          `json:"incomplete"`
	Unreadable []Gap         `json:"unreadable"`
	// Expect holds the patterns of --expect, and Outside the number of files that
	// changed and that none of them names. Both are missing without --expect. A file
	// that some steps do not save is not counted: they cannot tell.
	Expect  []string `json:"expect,omitempty"`
	Outside *int     `json:"outsideExpected,omitempty"`
}

// reviewRange picks the steps to look at.
func (r *stepReader) reviewRange(ctx context.Context, o ReviewOptions) (from, to int, err error) {
	if o.From > r.head || o.To > r.head {
		return 0, 0, fmt.Errorf("%s has steps 1 to %d", r.s.id, r.head)
	}
	if o.To > 0 && o.From >= o.To {
		return 0, 0, errors.New("--from must be an earlier step than --to")
	}
	if to = r.head; o.To > 0 {
		to = o.To
	}
	from = max(o.From, 1)
	if o.Last > 0 {
		from = max(from, to-o.Last)
	}
	if !o.Since.IsZero() {
		// Newest first, so that a long history is not read to its start.
		start := to
		for hi := to; hi >= from; hi -= 64 {
			if err := r.load(ctx, max(from, hi-63), hi); err != nil {
				return 0, 0, err
			}
			older := false
			for n := hi; n >= max(from, hi-63); n-- {
				if s, ok := r.read[n]; ok && s.CreatedAt.Before(o.Since) {
					older = true
					break
				}
				start = n - 1
			}
			if older {
				break
			}
		}
		from = max(from, start)
	}
	// Start from a step that can be read.
	for {
		if err := r.load(ctx, from, from); err != nil {
			return 0, 0, err
		}
		if _, ok := r.read[from]; ok || from == 1 {
			return from, to, nil
		}
		from--
	}
}

// Review looks at what changed over a range of steps and at what is on disk now. It
// changes nothing.
func (a *App) Review(ctx context.Context, o ReviewOptions) (v Review, err error) {
	v = Review{Workspace: o.Workspace, Files: []ReviewFile{}, Groups: []ReviewGroup{}}
	expected, err := newPathSet(o.Expect)
	if err != nil {
		return v, err
	}
	r, err := a.openSteps(ctx, o.Workspace)
	if err != nil {
		return v, err
	}
	defer r.close(ctx)
	v.Session, v.HeadStep = r.s.id, r.head
	if v.FromStep, v.ToStep, err = r.reviewRange(ctx, o); err != nil {
		return v, err
	}
	if err := r.load(ctx, v.FromStep, v.ToStep); err != nil {
		return v, err
	}
	v.FromAt, v.ToAt = r.read[v.FromStep].CreatedAt, r.read[v.ToStep].CreatedAt

	files := map[string]*ReviewFile{}
	var order []string
	add := func(b Between, changes []FileChange) error {
		rest, git := others(changes, "")
		if len(rest)+git > 0 {
			v.Groups = append(v.Groups, ReviewGroup{b, rest, git})
		}
		for _, c := range rest {
			f := files[c.Path]
			if f == nil {
				f = &ReviewFile{Path: c.Path, Created: c.Kind == engine.Added, FirstStep: b.To}
				files[c.Path] = f
				order = append(order, c.Path)
			}
			f.MovedTo, f.last = "", c.Kind
			switch c.Kind {
			case engine.Added:
				f.Added++
				if f.Deleted > 0 {
					f.BackIn, f.SameContent = b.To, r.sameAs(ctx, b.To, *f, c)
				}
			case engine.Modified:
				f.Changed++
			case engine.Deleted:
				f.Deleted++
				f.LastStep, f.DeletedIn, f.Size, f.id, f.SameContent = b.From, b.To, c.size, c.id, nil
				f.MovedTo = movedTo(c, rest)
			case Excluded:
				f.LastStep = b.From
			}
		}
		return nil
	}
	if err := r.walk(ctx, v.FromStep+1, v.ToStep, nil, add); err != nil {
		return v, err
	}
	if v.ToStep == r.head {
		if changes, err := r.unsaved(ctx); ctx.Err() != nil {
			return v, ctx.Err()
		} else if err != nil {
			r.bad[r.head] = a.Redact(fmt.Sprintf("the files on disk cannot be compared with step %d: %v", r.head, err))
		} else {
			v.Unsaved = true
			_ = add(Between{From: r.head, At: time.Now().UTC()}, changes)
		}
	}
	v.Unreadable = r.gaps(v.FromStep, v.ToStep)
	v.Incomplete = len(v.Unreadable) > 0

	now := newDisk(o.Workspace)
	for _, p := range order {
		f := files[p]
		f.OnDisk = now.has(p)
		switch {
		case f.last == Excluded || f.last == Included:
			f.State = StateNotSaved
		case f.OnDisk && f.Deleted > 0:
			f.State = StateBack
		case f.OnDisk && f.Created:
			f.State = StateNew
		case f.OnDisk:
			f.State = StateChanged
		case f.MovedTo != "" && arrived(files, now, f.MovedTo):
			f.State = StateMoved
		case f.last == engine.Deleted:
			f.State = StateGone
		default: // still there at the end of the range
			f.State, f.LastStep, f.DeletedIn, f.BackIn = StateGone, v.ToStep, 0, 0
		}
		if f.State != StateMoved {
			f.MovedTo = ""
		}
	}
	slices.Sort(order)
	if len(o.Expect) > 0 {
		v.Expect, v.Outside = o.Expect, new(int)
	}
	for _, p := range order {
		f := files[p]
		if v.Outside != nil && f.State != StateNotSaved && !expected.has(p) {
			f.Outside = true
			*v.Outside++
		}
		v.Files = append(v.Files, *f)
	}
	return v, nil
}

// movedTo finds a file that appeared in the same step with the same content.
func movedTo(gone FileChange, changes []FileChange) string {
	to := ""
	for _, c := range changes {
		if c.Kind != engine.Added || c.id == "" || c.id != gone.id || gone.size == 0 {
			continue
		}
		if path.Base(c.Path) == path.Base(gone.Path) {
			return c.Path
		}
		if to == "" {
			to = c.Path
		}
	}
	return to
}

// arrived reports whether the file that something was moved to is there, or was
// itself moved to one that is.
func arrived(files map[string]*ReviewFile, now *disk, p string) bool {
	for range 100 { // a file can move in a circle
		if now.has(p) {
			return true
		}
		f := files[p]
		if f == nil || f.MovedTo == "" {
			return false
		}
		p = f.MovedTo
	}
	return false
}

// sameAs compares a file that came back in a step with what it was when it was
// deleted. Nil means that it is not known.
func (r *stepReader) sameAs(ctx context.Context, step int, f ReviewFile, c FileChange) *bool {
	id := c.id
	if s, ok := r.read[step]; ok && id == "" {
		if e, err := r.eng.SnapshotEntry(ctx, s.Snapshots[engine.WorkspaceSource], c.Path); err == nil {
			id = e.ID()
		}
	}
	if id == "" || f.id == "" {
		return nil
	}
	same := id == f.id
	return &same
}

// unsaved lists how the disk differs from the latest step.
func (r *stepReader) unsaved(ctx context.Context) ([]FileChange, error) {
	head, err := r.step(ctx, r.head)
	if err != nil {
		return nil, err
	}
	t, err := r.a.target(config.Root{}, r.cfg)
	if err != nil {
		return nil, err
	}
	secrets, err := r.a.savesSecrets(t, r.cfg)
	if err != nil {
		return nil, err
	}
	res, err := r.eng.Revert(ctx, head.Snapshots[engine.WorkspaceSource], r.ws, engine.RevertOptions{
		IgnoreRules: engine.DefaultIgnores, DryRun: true, Secrets: head.Secrets, CurrentSecrets: secrets,
	})
	if err != nil {
		return nil, err
	}
	out := []FileChange{}
	for _, c := range res.Changes { // what it would take to go back is the opposite of what happened
		kind := map[string]string{engine.Added: engine.Deleted, engine.Deleted: engine.Added}[c.Kind]
		if kind == "" {
			kind = c.Kind
		}
		f := FileChange{Path: c.Path, Kind: kind, size: c.Size}
		if kind == engine.Deleted {
			if e, err := r.eng.SnapshotEntry(ctx, head.Snapshots[engine.WorkspaceSource], c.Path); err == nil {
				f.id = e.ID()
			}
		}
		out = append(out, f)
	}
	return out, nil
}
