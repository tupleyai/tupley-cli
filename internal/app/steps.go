package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

// This file reads what the steps of a workspace say about its files, for recover,
// history and review. None of it writes to the storage.

// Kinds of FileChange, besides those of engine.Change. A file that is missing from
// a step was not always deleted: it may only have become ignored.
const (
	Excluded = "excluded" // the later step does not save it any more
	Included = "included" // the earlier step did not save it
)

// FileChange is a file that differs between two steps.
type FileChange struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	size int64  // -1 if not known; of the old content if deleted
	id   string // of the same content; "" if not known
}

// Between is what is known about a change: it happened after one step was saved and
// before the next one was. The fields after To describe the save of step To. They do
// not say what made the change.
type Between struct {
	From      int       `json:"fromStep"` // 0 if To is the first step
	To        int       `json:"toStep"`   // 0 means that no step has it yet
	At        time.Time `json:"at"`       // when step To was saved
	Trigger   string    `json:"trigger,omitempty"`
	ToolName  string    `json:"toolName,omitempty"`
	Coalesced int       `json:"coalesced,omitempty"` // tool calls that step To stands for
	Note      string    `json:"note,omitempty"`
	// RewoundFrom is set if step To is the result of an undo or a rewind.
	RewoundFrom int `json:"rewoundFrom,omitempty"`
}

func between(from int, s meta.Step) Between {
	return Between{From: from, To: s.Step, At: s.CreatedAt, Trigger: s.Trigger, ToolName: s.ToolName,
		Coalesced: s.Coalesced, Note: s.Note, RewoundFrom: s.RewoundFrom}
}

// Gap is a step that cannot be read.
type Gap struct {
	Step   int    `json:"step"`
	Reason string `json:"reason"`
}

// stepReader reads the steps of the session of a workspace.
type stepReader struct {
	a    *App
	s    *session
	eng  engine.Engine
	ws   string
	cfg  config.Workspace
	head int
	read map[int]meta.Step
	bad  map[int]string // steps that cannot be read, and why
}

func (a *App) openSteps(ctx context.Context, ws string) (*stepReader, error) {
	if err := a.CheckReady(ws); err != nil {
		return nil, err
	}
	cfg, _, err := workspaceConfig(ws)
	if err != nil {
		return nil, err
	}
	s, err := a.openRead(ctx, ws, "", config.Root{})
	if err != nil {
		return nil, err
	}
	head, _, headBytes, err := s.meta.Head(ctx)
	if err != nil {
		return nil, err
	}
	if head.Step == 0 {
		return nil, fmt.Errorf("%s has no saved steps yet", s.id)
	}
	eng, err := a.engine(ctx, s, engine.Config{ReadOnly: true, Trusted: a.upToDate(s, knownHead{Hash: meta.ContentHash(headBytes)})})
	if err != nil {
		return nil, err
	}
	return &stepReader{a: a, s: s, eng: eng, ws: ws, cfg: cfg, head: head.Step, read: map[int]meta.Step{}, bad: map[int]string{}}, nil
}

func (r *stepReader) close(ctx context.Context) { r.eng.Close(context.WithoutCancel(ctx)) }

// load reads the records of steps from to to. One that cannot be read goes to r.bad.
func (r *stepReader) load(ctx context.Context, from, to int) error {
	n := to - from + 1
	if n <= 0 {
		return nil
	}
	steps, errs := make([]meta.Step, n), make([]error, n)
	_ = parallel(n, func(i int) error {
		if s, ok := r.read[from+i]; ok {
			steps[i] = s
		} else if r.bad[from+i] == "" {
			steps[i], errs[i] = r.s.meta.Step(ctx, from+i)
		}
		return nil
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for i, s := range steps {
		switch {
		case errs[i] != nil:
			r.bad[from+i] = r.a.Redact(errs[i].Error())
		case r.bad[from+i] != "":
		case s.Snapshots[engine.WorkspaceSource] == "":
			r.bad[from+i] = fmt.Sprintf("step %d has no workspace snapshot", from+i)
		default:
			r.read[from+i] = s
		}
	}
	return nil
}

// step returns the record of one step, or an error that names it.
func (r *stepReader) step(ctx context.Context, n int) (meta.Step, error) {
	if n < 1 || n > r.head {
		return meta.Step{}, fmt.Errorf("%s has steps 1 to %d, not %d", r.s.id, r.head, n)
	}
	if err := r.load(ctx, n, n); err != nil {
		return meta.Step{}, err
	}
	if s, ok := r.read[n]; ok {
		return s, nil
	}
	return meta.Step{}, errors.New(r.bad[n])
}

// gaps lists the steps from from to to that could not be read.
func (r *stepReader) gaps(from, to int) []Gap {
	out := []Gap{}
	for n, why := range r.bad {
		if n >= from && n <= to {
			out = append(out, Gap{n, why})
		}
	}
	slices.SortFunc(out, func(a, b Gap) int { return a.Step - b.Step })
	return out
}

// walk calls fn with the changes that each step from from to to made to the step
// before it. The records must be loaded, from step from-1 on. Steps that want does
// not ask for are skipped, which saves the comparison. Where a step cannot be read,
// the next one is compared with the last one that can.
func (r *stepReader) walk(ctx context.Context, from, to int, want func(meta.Step) bool, fn func(Between, []FileChange) error) error {
	var last meta.Step
	for n := max(from-1, 1); n <= to; n++ {
		step, ok := r.read[n]
		if !ok {
			continue
		}
		prev := last
		last = step
		if n < from || n > 1 && prev.Step == 0 {
			continue // nothing to compare with
		}
		if prev.Step == n-1 && want != nil && !want(step) {
			continue
		}
		changes, err := r.changes(ctx, prev, step)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			r.bad[n] = r.a.Redact(fmt.Sprintf("the files of step %d cannot be compared with those of step %d: %v", n, prev.Step, err))
			continue
		}
		if err := fn(between(prev.Step, step), changes); err != nil {
			return err
		}
	}
	return nil
}

// complete reports whether the record of a step names every file that changed.
func complete(s meta.Step) bool {
	return s.Summary.Added+s.Summary.Modified+s.Summary.Deleted == len(s.ChangedFiles)
}

// changes lists the files that differ between two steps. Prev is empty for step 1.
// The record of a step has the names but not what happened to each, so the snapshots
// are compared unless the counts leave no doubt.
func (r *stepReader) changes(ctx context.Context, prev, step meta.Step) ([]FileChange, error) {
	out := []FileChange{}
	sum := step.Summary
	if kind := map[bool]string{true: engine.Added, false: engine.Modified}[sum.Added > 0]; prev.Step == step.Step-1 &&
		complete(step) && sum.Deleted == 0 && (sum.Added == 0 || sum.Modified == 0) {
		for _, p := range step.ChangedFiles {
			out = append(out, FileChange{Path: p, Kind: kind, size: -1})
		}
	} else {
		diff, err := r.eng.Diff(ctx, prev.Snapshots[engine.WorkspaceSource], step.Snapshots[engine.WorkspaceSource])
		if err != nil {
			return nil, err
		}
		for _, c := range diff {
			out = append(out, FileChange{Path: c.Path, Kind: c.Kind, size: c.Size, id: c.ID})
		}
	}
	// What is saved can only have changed with an ignore file or the setting for
	// secret files.
	if prev.Step == 0 || prev.Secrets == step.Secrets && !slices.ContainsFunc(out, func(c FileChange) bool { return path.Base(c.Path) == engine.IgnoreFile }) {
		return out, nil
	}
	for i, c := range out {
		s, kind := step, Excluded
		switch c.Kind {
		case engine.Added:
			s, kind = prev, Included
		case engine.Modified:
			continue
		}
		no, err := r.excluded(ctx, s, c.Path)
		if err != nil {
			return nil, err
		}
		if no {
			out[i].Kind = kind
		}
	}
	return out, nil
}

func (r *stepReader) excluded(ctx context.Context, s meta.Step, rel string) (bool, error) {
	return r.eng.Excluded(ctx, s.Snapshots[engine.WorkspaceSource], rel, engine.DefaultIgnores, s.Secrets)
}

// disk looks at files of the workspace as they are now, by their exact names, and
// does not follow links.
type disk struct {
	ws   string
	dirs map[string]map[string]os.DirEntry
}

func newDisk(ws string) *disk { return &disk{ws, map[string]map[string]os.DirEntry{}} }

func (d *disk) dir(rel string) map[string]os.DirEntry {
	if m, ok := d.dirs[rel]; ok {
		return m
	}
	m := map[string]os.DirEntry{}
	d.dirs[rel] = m
	if rel != "." {
		if e := d.dir(path.Dir(rel))[path.Base(rel)]; e == nil || !e.IsDir() {
			return m
		}
	}
	entries, _ := os.ReadDir(filepath.Join(d.ws, filepath.FromSlash(rel)))
	for _, e := range entries {
		m[e.Name()] = e
	}
	return m
}

// has reports whether a file or a link, but not a directory, is there.
func (d *disk) has(rel string) bool {
	e := d.dir(path.Dir(rel))[path.Base(rel)]
	return e != nil && !e.IsDir()
}

// cleanPath checks a path that the user gave: relative to the workspace, and in it.
func cleanPath(p string) (string, error) {
	clean := path.Clean(filepath.ToSlash(p))
	switch {
	case p == "" || clean == ".":
		return "", errors.New("the path of a file is missing")
	case strings.ContainsRune(p, 0):
		return "", errors.New("the path has a zero byte")
	case path.IsAbs(clean), filepath.VolumeName(p) != "": // a drive on Windows
		return "", fmt.Errorf("%s is an absolute path; give it relative to the workspace, as `tupley review` prints it", p)
	case slices.Contains(strings.Split(filepath.ToSlash(p), "/"), ".."):
		return "", fmt.Errorf("%s has \"..\" in it; give the path relative to the workspace", p)
	}
	return clean, nil
}

// ShowPath makes a file name safe to print: names can hold line breaks and terminal
// control codes.
func ShowPath(p string) string {
	if strings.ContainsFunc(p, func(c rune) bool { return !unicode.IsPrint(c) }) {
		return fmt.Sprintf("%q", p)
	}
	return p
}
