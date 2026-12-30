package app

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"

	"github.com/tupleyai/tupley-cli/internal/engine"
)

// States of a file in History.
const (
	FileSaved       = "saved"       // the latest step has it
	FileDeleted     = "deleted"     // an earlier step has it, and a later one does not
	FileExcluded    = "excluded"    // saves leave it out
	FileNeverSaved  = "never-saved" // no step has it, and nothing says that it is left out
	FileUnknown     = "unknown"     // steps that cannot be read may have had it
	maxHistoryHints = 20
)

// FileEvent is one change of the file.
type FileEvent struct {
	Between
	Kind string `json:"kind"` // added, modified, deleted, excluded or included
	// Others are the other files that changed between the same two steps, without
	// those of .git, which GitFiles counts.
	Others   []FileChange `json:"others"`
	GitFiles int          `json:"gitFiles,omitempty"`
}

// History is what the steps say about one file.
type History struct {
	Session   string `json:"session"`
	Workspace string `json:"workspace"`
	Path      string `json:"path"`
	HeadStep  int    `json:"headStep"`
	State     string `json:"state"`
	// LastStep is the last step that has the file, 0 if none has.
	LastStep int  `json:"lastStep"`
	OnDisk   bool `json:"onDisk"` // it is in the workspace now
	// Incomplete says that Unreadable steps may have changed it too.
	Incomplete bool        `json:"incomplete"`
	Unreadable []Gap       `json:"unreadable"`
	Events     []FileEvent `json:"events"` // oldest first
	// Similar are files with the same name elsewhere, or below the path if it is a
	// directory. Only filled in if no step has the file itself.
	Similar []string `json:"similar"`
	// ForkedFrom has the steps before step 1, if there are any.
	ForkedFrom string `json:"forkedFrom,omitempty"`
}

// others are the changes of a step without one path and without those of .git.
func others(changes []FileChange, rel string) (out []FileChange, git int) {
	out = []FileChange{}
	for _, c := range changes {
		switch {
		case c.Path == rel:
		case strings.HasPrefix(c.Path, ".git/"):
			git++
		default:
			out = append(out, c)
		}
	}
	return out, git
}

// History finds the steps between which one file changed.
func (a *App) History(ctx context.Context, ws, file string) (h History, err error) {
	h = History{Workspace: ws, Events: []FileEvent{}, Similar: []string{}}
	if h.Path, err = cleanPath(file); err != nil {
		return h, err
	}
	r, err := a.openSteps(ctx, ws)
	if err != nil {
		return h, err
	}
	defer r.close(ctx)
	h.Session, h.HeadStep, h.OnDisk = r.s.id, r.head, newDisk(ws).has(h.Path)
	events, err := r.trace(ctx, h.Path)
	if err != nil {
		return h, err
	}
	for _, e := range events {
		rest, git := others(e.changes, h.Path)
		h.Events = append(h.Events, FileEvent{e.Between, e.kind, rest, git})
	}
	if s, err := r.s.meta.Session(ctx); err == nil && s.Parent != nil {
		h.ForkedFrom = s.Parent.SessionID
	}

	head, known := r.read[r.head]
	inHead := false
	if known {
		e, err := r.eng.SnapshotEntry(ctx, head.Snapshots[engine.WorkspaceSource], h.Path)
		if inHead = err == nil && e.Type != engine.TypeDir; err != nil && !errors.Is(err, engine.ErrNotInSnapshot) {
			r.bad[r.head], known = r.a.Redact(err.Error()), false
		}
	}
	last := ""
	if len(h.Events) > 0 {
		last = h.Events[len(h.Events)-1].Kind
	}
	switch {
	case inHead:
		h.State, h.LastStep = FileSaved, r.head
	case last == engine.Deleted:
		h.State, h.LastStep = FileDeleted, h.Events[len(h.Events)-1].From
	case last == Excluded:
		h.State, h.LastStep = FileExcluded, h.Events[len(h.Events)-1].From
	case last != "":
		h.State, h.LastStep = FileUnknown, h.Events[len(h.Events)-1].To
	default:
		out := false
		if known {
			if out, err = r.excluded(ctx, head, h.Path); err != nil {
				return h, err
			}
		}
		for _, s := range r.read {
			out = out || slices.Contains(s.SkippedSecrets, h.Path)
		}
		switch {
		case out:
			h.State = FileExcluded
		case !known || len(r.bad) > 0:
			h.State = FileUnknown
		default:
			h.State = FileNeverSaved
		}
	}
	h.Unreadable = r.gaps(1, r.head)
	h.Incomplete = len(h.Unreadable) > 0
	if h.LastStep == 0 {
		h.Similar = r.similar(h.Path)
	}
	return h, nil
}

// similar looks in the records for files that the user may have meant.
func (r *stepReader) similar(rel string) []string {
	out := []string{}
	seen := map[string]bool{}
	for n := r.head; n > 0; n-- {
		for _, p := range r.read[n].ChangedFiles {
			if seen[p] || strings.HasPrefix(p, ".git/") || path.Base(p) != path.Base(rel) && !strings.HasPrefix(p, rel+"/") {
				continue
			}
			if seen[p] = true; len(out) < maxHistoryHints {
				out = append(out, p)
			}
		}
	}
	slices.Sort(out)
	return out
}
