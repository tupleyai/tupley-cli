package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

// RecoverOptions are the flags of `tupley recover`.
type RecoverOptions struct {
	Workspace string
	Path      string // relative to the workspace
	From      int    // the step to take it from; 0 means the last one that has it
	To        string // where to put it, relative to the workspace; "" means Path
	Apply     bool   // without it nothing is written
}

// RecoverResult says what a recover did or, without Apply, what it would do.
type RecoverResult struct {
	Session   string    `json:"session"`
	Workspace string    `json:"workspace"`
	Path      string    `json:"path"`
	Step      int       `json:"step"` // the one the file is taken from
	StepAt    time.Time `json:"stepAt"`
	To        string    `json:"to"`
	Size      int64     `json:"size"`
	Mode      string    `json:"mode"` // permission bits, octal
	// Exists says that there is something at To. SameContent says that it is a file
	// with the content and the permissions of the step.
	Exists      bool     `json:"exists"`
	SameContent bool     `json:"sameContent"`
	NewDirs     []string `json:"newDirs"` // directories that have to be made
	Written     bool     `json:"written"`
	// AgentPrompt is a text for the agent, whose conversation was not changed.
	AgentPrompt string `json:"agentPrompt"`
}

// ErrTargetExists means that recover would have to replace something.
var ErrTargetExists = errors.New("nothing was written, because recover never replaces a file")

// pathEvent is a change of one file, with the others of the same step.
type pathEvent struct {
	Between
	kind    string
	changes []FileChange
}

// trace finds all changes of one file, oldest first.
func (r *stepReader) trace(ctx context.Context, rel string) (out []pathEvent, err error) {
	if err := r.load(ctx, 1, r.head); err != nil {
		return nil, err
	}
	err = r.walk(ctx, 1, r.head, func(s meta.Step) bool {
		return !complete(s) || slices.Contains(s.ChangedFiles, rel)
	}, func(b Between, changes []FileChange) error {
		if i := slices.IndexFunc(changes, func(c FileChange) bool { return c.Path == rel }); i >= 0 {
			out = append(out, pathEvent{b, changes[i].Kind, changes})
		}
		return nil
	})
	return out, err
}

// lastWith returns the last step that has the file, or 0.
func (r *stepReader) lastWith(ctx context.Context, rel string) (int, error) {
	if head, err := r.step(ctx, r.head); err == nil {
		if _, err := r.eng.SnapshotEntry(ctx, head.Snapshots[engine.WorkspaceSource], rel); err == nil {
			return r.head, nil
		}
	}
	events, err := r.trace(ctx, rel)
	if err != nil {
		return 0, err
	}
	for _, e := range slices.Backward(events) {
		if e.kind == engine.Deleted || e.kind == Excluded {
			return e.From, nil
		}
		return e.To, nil
	}
	return 0, nil
}

// Recover puts one file of a step back. It does not touch anything else: not the
// other files, not git and not the conversation.
func (a *App) Recover(ctx context.Context, o RecoverOptions) (res RecoverResult, err error) {
	res = RecoverResult{Workspace: o.Workspace, NewDirs: []string{}}
	if res.Path, err = cleanPath(o.Path); err != nil {
		return res, err
	}
	if res.To = res.Path; o.To != "" {
		if res.To, err = cleanPath(o.To); err != nil {
			return res, err
		}
		if strings.HasSuffix(o.To, "/") || strings.HasSuffix(o.To, string(filepath.Separator)) {
			res.To = path.Join(res.To, path.Base(res.Path))
		}
	}
	r, err := a.openSteps(ctx, o.Workspace)
	if err != nil {
		return res, err
	}
	defer r.close(ctx)
	res.Session, res.Step = r.s.id, o.From
	if o.From == 0 {
		if res.Step, err = r.lastWith(ctx, res.Path); err != nil {
			return res, err
		}
		if res.Step == 0 {
			return res, fmt.Errorf("no step has a file %s; `tupley history --path` says why", ShowPath(res.Path))
		}
	}
	step, err := r.step(ctx, res.Step)
	if err != nil {
		return res, err
	}
	res.StepAt = step.CreatedAt
	entry, err := r.eng.SnapshotEntry(ctx, step.Snapshots[engine.WorkspaceSource], res.Path)
	if errors.Is(err, engine.ErrNotInSnapshot) {
		if last, err := r.lastWith(ctx, res.Path); err == nil && last > 0 {
			return res, fmt.Errorf("step %d does not have %s; the last step that has it is %d", res.Step, ShowPath(res.Path), last)
		}
		return res, fmt.Errorf("step %d does not have %s; `tupley history --path` says why", res.Step, ShowPath(res.Path))
	}
	if err != nil {
		return res, fmt.Errorf("step %d cannot be read, so nothing was changed: %w", res.Step, err)
	}
	if entry.Type != engine.TypeFile || !entry.Mode().IsRegular() {
		return res, fmt.Errorf("%s is not a regular file in step %d; recover handles only those (`tupley rewind %d --files-only` brings back everything)", ShowPath(res.Path), res.Step, res.Step)
	}
	mode := entry.Mode().Perm()
	res.Size, res.Mode = entry.Size, fmt.Sprintf("%04o", mode)

	if why := engine.BadName(res.To); why != "" {
		return res, fmt.Errorf("nothing was written: %s cannot be a file here: %s; give it another name with --to", ShowPath(res.To), why)
	}

	root, err := os.OpenRoot(o.Workspace)
	if err != nil {
		return res, err
	}
	defer root.Close()
	there, missing, err := lookAt(root, res.To)
	if err != nil {
		return res, err
	}
	res.NewDirs = append(res.NewDirs, missing...)
	if there != nil {
		res.Exists = true
		if there.Mode().IsRegular() && engine.SameMode(there.Mode(), entry.Mode()) && there.Size() == entry.Size {
			if res.SameContent, err = sameContent(ctx, root, res.To, entry); err != nil {
				return res, err
			}
		}
	}
	res.AgentPrompt = agentPrompt(res.Path, res.To)
	if !o.Apply {
		return res, nil
	}
	if res.Exists {
		return res, fmt.Errorf("%w: %s exists now; put the copy somewhere else with --to", ErrTargetExists, ShowPath(res.To))
	}
	dirMode := func(dir string) os.FileMode {
		if res.To == res.Path {
			if e, err := r.eng.SnapshotEntry(ctx, step.Snapshots[engine.WorkspaceSource], dir); err == nil {
				return e.Mode().Perm()
			}
		}
		return 0o755
	}
	err = placeFile(root, res.To, missing, mode, dirMode, func(w io.Writer) error {
		f, err := entry.Open(ctx)
		if err != nil {
			return err
		}
		defer f.Close()
		n, err := io.Copy(w, f)
		if err == nil && n != entry.Size {
			err = fmt.Errorf("step %d has %d bytes of it, not %d", res.Step, n, entry.Size)
		}
		return err
	})
	if err != nil {
		return res, err
	}
	res.Written = true
	return res, nil
}

// agentPrompt says to an agent what recover did. It names files, but nothing of what
// is in them.
func agentPrompt(rel, to string) string {
	if to != rel {
		return fmt.Sprintf("I put an earlier version of `%s` at `%s`. `%s` itself is as you left it. "+
			"Compare the two and tell me what differs before you change either. Do not delete the copy.", ShowPath(rel), ShowPath(to), ShowPath(rel))
	}
	return fmt.Sprintf("The file `%s` is back, with the content it had at an earlier point of this work. Your memory of it may be out of date. "+
		"Read it again before you use or change it, check whether what you did since still fits, and tell me what does not. Do not delete it.", ShowPath(rel))
}

// lookAt finds what is at a path of the workspace, and which of the directories
// above it are missing. It refuses a path that leads through a link, or into the
// directories of git and Tupley under any spelling the file system accepts.
func lookAt(root *os.Root, rel string) (there os.FileInfo, missing []string, err error) {
	for _, n := range strings.Split(rel, "/") {
		if strings.EqualFold(n, ".git") || strings.EqualFold(n, engine.LocalDir) {
			return nil, nil, fmt.Errorf("%s is in a directory of git or Tupley; recover does not write there (use --to for another place)", ShowPath(rel))
		}
	}
	var private []os.FileInfo
	for _, n := range []string{".git", engine.LocalDir} {
		if st, err := root.Lstat(n); err == nil {
			private = append(private, st)
		}
	}
	names := strings.Split(rel, "/")
	for i := range names {
		p := strings.Join(names[:i+1], "/")
		st, err := root.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			for j := i; j < len(names)-1; j++ {
				missing = append(missing, strings.Join(names[:j+1], "/"))
			}
			return nil, missing, nil
		}
		if err != nil {
			return nil, nil, err
		}
		if slices.ContainsFunc(private, func(f os.FileInfo) bool { return os.SameFile(f, st) }) {
			return nil, nil, fmt.Errorf("%s is in a directory of git or Tupley; recover does not write there", ShowPath(rel))
		}
		if i == len(names)-1 {
			return st, nil, nil
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, nil, fmt.Errorf("%s is a link now, so %s could end up somewhere else; use --to for another place", ShowPath(p), ShowPath(rel))
		}
		if !st.IsDir() {
			return nil, nil, fmt.Errorf("%s is a file now, so %s cannot be put there; use --to for another place", ShowPath(p), ShowPath(rel))
		}
	}
	return nil, nil, nil
}

func sameContent(ctx context.Context, root *os.Root, rel string, e engine.Entry) (bool, error) {
	a, err := root.Open(rel)
	if errors.Is(err, os.ErrPermission) || errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	defer a.Close()
	b, err := e.Open(ctx)
	if err != nil {
		return false, err
	}
	defer b.Close()
	x, y := make([]byte, 256<<10), make([]byte, 256<<10)
	for {
		n, errA := io.ReadFull(a, x)
		m, errB := io.ReadFull(b, y)
		if !bytes.Equal(x[:n], y[:m]) {
			return false, nil
		}
		for _, err := range []error{errA, errB} {
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				return false, err
			}
		}
		if errA != nil || errB != nil {
			return true, nil
		}
	}
}

// placeFile writes a new file. The whole content goes to a file in .tupley first,
// which no save looks at, and is then linked into place. A link never replaces
// anything, so whatever appears at the path in the meantime is safe. After a failure
// the workspace is as it was.
func placeFile(root *os.Root, rel string, missing []string, mode os.FileMode, dirMode func(string) os.FileMode, fill func(io.Writer) error) (err error) {
	if err := root.Mkdir(engine.LocalDir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	id := make([]byte, 8)
	rand.Read(id) // never fails
	tmp := engine.LocalDir + "/recover-" + hex.EncodeToString(id)
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	defer root.Remove(tmp)
	defer f.Close()
	if err := fill(f); err != nil {
		return fmt.Errorf("nothing was changed, because the file could not be read from the step: %w", err)
	}
	if err := errors.Join(f.Chmod(mode), f.Sync()); err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}

	var made []string
	defer func() {
		if err != nil {
			for _, d := range slices.Backward(made) {
				_ = root.Remove(d) // fails, as intended, if something else is in it now
			}
		}
	}()
	for _, d := range missing {
		if err := root.Mkdir(d, 0o700); err != nil {
			return fmt.Errorf("the directory %s could not be made: %w", ShowPath(d), err)
		}
		made = append(made, d)
	}
	// Look again: links may have appeared since.
	if there, _, err := lookAt(root, rel); err != nil {
		return err
	} else if there != nil {
		return fmt.Errorf("%w: %s has just appeared", ErrTargetExists, ShowPath(rel))
	}
	err = root.Link(tmp, rel)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%w: %s has just appeared", ErrTargetExists, ShowPath(rel))
	}
	if errors.Is(err, os.ErrPermission) && !canLink(root, tmp) || err != nil && !errors.Is(err, os.ErrPermission) {
		// Another file system, or one without hard links.
		err = copyNew(root, f, rel, mode)
	}
	if err != nil {
		return fmt.Errorf("%s was not written: %w", ShowPath(rel), err)
	}
	for _, d := range slices.Backward(made) {
		if err := root.Chmod(d, dirMode(d)); err != nil {
			return fmt.Errorf("%s was not written: %w", ShowPath(rel), errors.Join(err, root.Remove(rel)))
		}
	}
	return nil
}

// canLink tells a file system without hard links from a directory that may not be
// written: both answer "not permitted".
func canLink(root *os.Root, tmp string) bool {
	probe := tmp + ".link"
	defer root.Remove(probe)
	return root.Link(tmp, probe) == nil
}

func copyNew(root *os.Root, from *os.File, rel string, mode os.FileMode) error {
	if _, err := from.Seek(0, io.SeekStart); err != nil {
		return err
	}
	to, err := root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return ErrTargetExists
	} else if err != nil {
		return err
	}
	_, err = io.Copy(to, from)
	if err = errors.Join(err, to.Chmod(mode), to.Sync(), to.Close()); err != nil {
		return errors.Join(err, root.Remove(rel))
	}
	return nil
}
