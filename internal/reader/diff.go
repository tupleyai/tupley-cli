package reader

import (
	"context"
	"sync"

	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

const (
	maxDiffFiles = 200
	maxPatch     = 2_000_000 // all patches together
	maxDiffSide  = 4 << 20   // a larger file is listed without a patch
	maxDiffRead  = 64 << 20  // all files together
	diffWorkers  = 8
)

type fileDiff struct {
	Path      string `json:"path"`
	Status    string `json:"status"`
	Binary    bool   `json:"binary"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Patch     string `json:"patch"`
	Truncated bool   `json:"truncated"`
}

type diffResponse struct {
	FromStep  int        `json:"fromStep"`
	Step      int        `json:"step"`
	Files     []fileDiff `json:"files"`
	Truncated bool       `json:"truncated"`
}

func diff(ctx context.Context, s *session, r Request, rec meta.Step) (any, error) {
	from := r.Step - 1
	if r.FromStep != nil {
		from = *r.FromStep
	}
	if from < 0 {
		return nil, errorf(CodeBadRequest, "fromStep must not be negative")
	}
	id, err := workspaceID(rec)
	if err != nil {
		return nil, err
	}
	fromID := ""
	if from > 0 { // step 0 is the empty workspace
		prev, err := s.step(ctx, from)
		if err != nil {
			return nil, err
		}
		if fromID, err = workspaceID(prev); err != nil {
			return nil, err
		}
	}
	changes, more, err := s.rd.Changes(ctx, fromID, id, maxDiffFiles)
	if err != nil {
		return nil, err
	}

	out := diffResponse{FromStep: from, Step: r.Step, Files: make([]fileDiff, len(changes)), Truncated: more}
	errs := make([]error, len(changes))
	slots := make(chan struct{}, diffWorkers)
	var wg sync.WaitGroup
	var read int64
	for i, c := range changes {
		size := max(sizeOf(c.Old), sizeOf(c.New))
		read += sizeOf(c.Old) + sizeOf(c.New)
		full := size <= maxDiffSide && read <= maxDiffRead
		if !full {
			read -= sizeOf(c.Old) + sizeOf(c.New)
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			out.Files[i], errs[i] = diffFile(ctx, c, full)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}

	// Share out the space in order, so the first files are complete.
	left, encoded := maxPatch, maxBody
	for i := range out.Files {
		f := &out.Files[i]
		encoded -= jsonSize(f.Path) + 150
		if n := jsonSize(f.Patch); len(f.Patch) > left || n > encoded {
			// Escapes make the encoded text longer, by the same factor all over.
			f.Patch = cutPatch(f.Patch, min(left, encoded*len(f.Patch)/n))
			if jsonSize(f.Patch) > encoded {
				f.Patch = ""
			}
			f.Truncated = true
		}
		left -= len(f.Patch)
		encoded -= jsonSize(f.Patch)
		out.Truncated = out.Truncated || f.Truncated
	}
	return out, nil
}

func sizeOf(e *engine.Entry) int64 {
	if e == nil {
		return 0
	}
	return e.Size
}

// diffFile compares one file. Without full it only finds out whether the file is
// binary.
func diffFile(ctx context.Context, c engine.EntryChange, full bool) (fileDiff, error) {
	d := fileDiff{Path: c.Path, Status: engine.Modified}
	switch {
	case c.Old == nil:
		d.Status = engine.Added
	case c.New == nil:
		d.Status = engine.Deleted
	}
	var sides [2][]byte
	var errs [2]error
	var binary [2]bool
	var wg sync.WaitGroup
	for i, e := range []*engine.Entry{c.Old, c.New} {
		if e == nil || e.Type == engine.TypeOther {
			continue
		}
		wg.Go(func() {
			// Most binary files show themselves early. Do not read all of them.
			var b []byte
			if b, errs[i] = e.Read(ctx, sniffLen); errs[i] != nil {
				return
			}
			cut := int64(len(b)) < e.Size
			if _, binary[i] = text(b, cut); binary[i] || !cut || !full {
				sides[i] = b
				return
			}
			if b, errs[i] = e.Read(ctx, maxDiffSide); errs[i] == nil {
				sides[i], binary[i] = text(b, false)
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return d, err
		}
	}
	switch {
	case binary[0] || binary[1]:
		d.Binary = true
	case !full:
		d.Truncated = true
	default:
		d.Patch, d.Additions, d.Deletions = unified(string(sides[0]), string(sides[1]))
		if len(d.Patch) > maxPatch {
			d.Patch, d.Truncated = cutPatch(d.Patch, maxPatch), true
		}
	}
	return d, nil
}
