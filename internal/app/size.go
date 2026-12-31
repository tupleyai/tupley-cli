package app

import (
	"context"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

// SizeOptions are the flags of `tupley size`.
type SizeOptions struct {
	Workspace string
	Last      int // the last N steps; 0 means all
}

// SizePath is a file, or a directory at the top of the workspace, and what the steps
// saved of it.
type SizePath struct {
	Path string `json:"path"`
	// Versions counts the steps that saved the file anew, because it was new or had
	// changed. For a directory it is the sum over its files.
	Versions int `json:"versions"`
	// Bytes is the sum of the sizes of these versions. The store holds less: a part of
	// a file that did not change is stored once, and content is compressed.
	Bytes    int64 `json:"bytes"`
	Largest  int64 `json:"largestVersion"`
	Files    int   `json:"files,omitempty"` // of a directory
	LastStep int   `json:"lastStep"`
}

// SizeStep is a step and what it added to the store.
type SizeStep struct {
	Step     int       `json:"step"`
	At       time.Time `json:"at"`
	Trigger  string    `json:"trigger,omitempty"`
	ToolName string    `json:"toolName,omitempty"`
	Note     string    `json:"note,omitempty"`
	// Uploaded is what the save wrote to the store, for the files and for the agent's
	// conversation.
	Uploaded int64 `json:"bytesUploaded"`
	// Files are the largest files of the workspace that the step saved anew.
	Files []string `json:"files"`
}

// Size says what the steps of a session added to its store, and for which paths.
type Size struct {
	Session   string `json:"session"`
	Workspace string `json:"workspace"`
	FromStep  int    `json:"fromStep"` // the first step that was looked at
	ToStep    int    `json:"toStep"`
	HeadStep  int    `json:"headStep"`
	// Uploaded is the sum over the steps from FromStep to ToStep.
	Uploaded int64 `json:"bytesUploaded"`
	// OnDisk is the size of the whole session, for all of its steps, in a store on
	// this machine; nil for a bucket and for Tupley Cloud.
	OnDisk      *int64     `json:"bytesOnDisk"`
	StoreDir    string     `json:"storeDir,omitempty"`
	Files       []SizePath `json:"files"`       // by Bytes, largest first
	Directories []SizePath `json:"directories"` // of the top level, by Bytes
	Steps       []SizeStep `json:"largestSteps"`
	Incomplete  bool       `json:"incomplete"`
	Unreadable  []Gap      `json:"unreadable"`
}

// How many lines `tupley size` keeps of each list.
const (
	sizeFiles = 15
	sizeDirs  = 8
	sizeSteps = 5
)

// dirSize sums the files under dir.
func dirSize(dir string) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		n += info.Size()
		return nil
	})
	return n, err
}

// sessionOnDisk returns the size of a session in a store on this machine.
func sessionOnDisk(s *session) (dir string, n *int64) {
	if s.cloud != nil || s.loc.IsS3() || s.loc.Dir == "" {
		return "", nil
	}
	b, err := dirSize(s.loc.Dir)
	if err != nil {
		return "", nil
	}
	return s.loc.Dir, &b
}

// Size reads the steps and compares each with the one before. It changes nothing.
func (a *App) Size(ctx context.Context, o SizeOptions) (v Size, err error) {
	v = Size{Workspace: o.Workspace, Files: []SizePath{}, Directories: []SizePath{}, Steps: []SizeStep{}}
	r, err := a.openSteps(ctx, o.Workspace)
	if err != nil {
		return v, err
	}
	defer r.close(ctx)
	v.Session, v.HeadStep, v.ToStep, v.FromStep = r.s.id, r.head, r.head, 1
	if o.Last > 0 {
		v.FromStep = max(1, r.head-o.Last+1)
	}
	v.StoreDir, v.OnDisk = sessionOnDisk(r.s)
	if err := r.load(ctx, max(1, v.FromStep-1), v.ToStep); err != nil {
		return v, err
	}

	files := map[string]*SizePath{}
	var last meta.Step
	for n := max(1, v.FromStep-1); n <= v.ToStep; n++ {
		step, ok := r.read[n]
		if !ok {
			continue
		}
		prev := last
		last = step
		if n < v.FromStep {
			continue
		}
		v.Uploaded += step.Summary.BytesUploaded
		one := SizeStep{Step: n, At: step.CreatedAt, Trigger: step.Trigger, ToolName: step.ToolName, Note: step.Note,
			Uploaded: step.Summary.BytesUploaded, Files: []string{}}
		if n > 1 && prev.Step == 0 {
			// The step before cannot be read, so every file would count as new.
			v.Steps = append(v.Steps, one)
			continue
		}
		var saved []engine.Change
		if n == 1 || prev.Step != n-1 || step.Summary.Added+step.Summary.Modified > 0 {
			diff, err := r.eng.Diff(ctx, prev.Snapshots[engine.WorkspaceSource], step.Snapshots[engine.WorkspaceSource])
			if ctx.Err() != nil {
				return v, ctx.Err()
			}
			if err != nil {
				r.bad[n] = a.Redact(err.Error())
				continue
			}
			for _, c := range diff {
				if c.Kind != engine.Deleted {
					saved = append(saved, c)
				}
			}
		}
		slices.SortStableFunc(saved, func(x, y engine.Change) int { return int(min(max(y.Size-x.Size, -1), 1)) })
		for i, c := range saved {
			f := files[c.Path]
			if f == nil {
				f = &SizePath{Path: c.Path}
				files[c.Path] = f
			}
			f.Versions++
			f.Bytes += c.Size
			f.Largest, f.LastStep = max(f.Largest, c.Size), n
			if i < 3 {
				one.Files = append(one.Files, c.Path)
			}
		}
		v.Steps = append(v.Steps, one)
	}
	v.Unreadable = r.gaps(v.FromStep, v.ToStep)
	v.Incomplete = len(v.Unreadable) > 0

	dirs := map[string]*SizePath{}
	for _, f := range files {
		top, _, inDir := strings.Cut(f.Path, "/")
		if top != ".git" { // git's own files count as one directory
			v.Files = append(v.Files, *f)
		}
		if !inDir {
			continue
		}
		d := dirs[top]
		if d == nil {
			d = &SizePath{Path: top + "/"}
			dirs[top] = d
		}
		d.Files++
		d.Versions += f.Versions
		d.Bytes += f.Bytes
		d.Largest, d.LastStep = max(d.Largest, f.Largest), max(d.LastStep, f.LastStep)
	}
	for _, d := range dirs {
		v.Directories = append(v.Directories, *d)
	}
	bySize := func(x, y SizePath) int {
		if x.Bytes != y.Bytes {
			return int(min(max(y.Bytes-x.Bytes, -1), 1))
		}
		return strings.Compare(x.Path, y.Path)
	}
	slices.SortFunc(v.Files, bySize)
	slices.SortFunc(v.Directories, bySize)
	slices.SortStableFunc(v.Steps, func(x, y SizeStep) int { return int(min(max(y.Uploaded-x.Uploaded, -1), 1)) })
	v.Files = v.Files[:min(len(v.Files), sizeFiles)]
	v.Directories = v.Directories[:min(len(v.Directories), sizeDirs)]
	v.Steps = v.Steps[:min(len(v.Steps), sizeSteps)]
	return v, nil
}
