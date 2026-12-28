package reader

import (
	"bytes"
	"context"
	"unicode/utf8"

	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

type treeEntry struct {
	Name string `json:"name"`
	Type string `json:"type"` // "file", "dir" or "symlink"
	Size *int64 `json:"size,omitempty"`
}

type treeResponse struct {
	Path    string      `json:"path"`
	Entries []treeEntry `json:"entries"`
}

func workspaceID(rec meta.Step) (string, error) {
	id := rec.Snapshots[engine.WorkspaceSource]
	if id == "" {
		return "", errorf(CodeNotFound, "step %d has no workspace", rec.Step)
	}
	return id, nil
}

func tree(ctx context.Context, s *session, r Request, rec meta.Step) (any, error) {
	id, err := workspaceID(rec)
	if err != nil {
		return nil, err
	}
	entries, err := s.rd.List(ctx, id, r.Path)
	if err != nil {
		return nil, err
	}
	out := treeResponse{r.Path, make([]treeEntry, 0, len(entries))}
	for _, e := range entries {
		t := treeEntry{Name: e.Name, Type: e.Type}
		if e.Type != engine.TypeDir {
			t.Size = &e.Size
		}
		out.Entries = append(out.Entries, t)
	}
	return out, nil
}

type fileResponse struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	Binary    bool   `json:"binary"`
	Truncated bool   `json:"truncated"`
	Content   string `json:"content"`
}

// file returns the start of a file. For a symlink that is its target, as in git.
func file(ctx context.Context, s *session, r Request, rec meta.Step) (any, error) {
	if r.Path == "" {
		return nil, errorf(CodeBadRequest, "path is missing")
	}
	id, err := workspaceID(rec)
	if err != nil {
		return nil, err
	}
	e, err := s.rd.Stat(ctx, id, r.Path)
	if err != nil {
		return nil, err
	}
	limit := r.MaxBytes
	if limit == 0 {
		limit = defaultBytes
	}
	b, err := e.Read(ctx, min(limit, maxBody))
	if err != nil {
		return nil, err
	}
	out := fileResponse{Path: r.Path, Size: e.Size, Truncated: int64(len(b)) < e.Size}
	if b, out.Binary = text(b, out.Truncated); out.Binary {
		out.Truncated = false // nothing is shown, so nothing is cut
		return out, nil
	}
	out.Content = string(b)
	if jsonSize(out.Content) > maxBody {
		return nil, errorf(CodeTooLarge, "the file does not fit in one answer; ask for less with maxBytes")
	}
	return out, nil
}

// sniffLen is how much of a file git looks at to tell text from binary.
const sniffLen = 8000

// text reports whether b is binary: it has a NUL near the start, or is not UTF-8
// and so cannot be sent as it is. If b was cut, half a character at its end is
// removed.
func text(b []byte, cut bool) (_ []byte, binary bool) {
	if bytes.IndexByte(b[:min(len(b), sniffLen)], 0) >= 0 {
		return nil, true
	}
	if cut {
		for i := 1; i < utf8.UTFMax && i <= len(b); i++ {
			if c := b[len(b)-i]; utf8.RuneStart(c) {
				if !utf8.FullRune(b[len(b)-i:]) {
					b = b[:len(b)-i]
				}
				break
			}
		}
	}
	if !utf8.Valid(b) {
		return nil, true
	}
	return b, false
}
