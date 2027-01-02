package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/ignorefs"
	"github.com/kopia/kopia/fs/localfs"
)

var errDiffers = errors.New("differs")

// Unchanged implements Engine. It goes over the disk once, reads no file, and stops at
// the first difference.
func (k *Kopia) Unchanged(ctx context.Context, id, target string, ignoreRules []string, secrets bool) (bool, error) {
	e, _, err := k.root(ctx, id)
	if err != nil {
		return false, err
	}
	saved, ok := e.(fs.Directory)
	if !ok {
		return false, nil
	}
	saved = holdable(saved, &skipped{})
	if real, err := filepath.EvalSymlinks(target); err == nil {
		target = real
	}
	local, err := localfs.Directory(target)
	if err != nil {
		return false, err
	}
	f := &filterDir{Directory: local}
	if !secrets {
		f.secrets = func(string) {}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	var walk func(disk, saved fs.Directory) error
	walk = func(disk, saved fs.Directory) error {
		then := map[string]fs.Entry{}
		if err := fs.IterateEntries(ctx, saved, func(_ context.Context, e fs.Entry) error { then[e.Name()] = e; return nil }); err != nil {
			return err
		}
		var subs [][2]fs.Directory
		err := fs.IterateEntries(ctx, disk, func(_ context.Context, now fs.Entry) error {
			old, ok := then[now.Name()]
			if !ok || !SameMode(old.Mode(), now.Mode()) && !isLink(old, now) {
				return errDiffers
			}
			delete(then, now.Name())
			if d, ok := now.(fs.Directory); ok {
				o, ok := old.(fs.Directory)
				if !ok {
					return errDiffers
				}
				subs = append(subs, [2]fs.Directory{d, o})
				return nil
			}
			if !now.ModTime().Equal(old.ModTime()) || !isLink(old, now) && now.Size() != old.Size() {
				return errDiffers
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(then) > 0 {
			return errDiffers
		}
		for _, s := range subs {
			select {
			case slots <- struct{}{}:
				wg.Add(1)
				go func() {
					defer func() { <-slots; wg.Done() }()
					if err := walk(s[0], s[1]); err != nil {
						cancel(err)
					}
				}()
			default:
				if err := walk(s[0], s[1]); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(ignorefs.New(f, policyTree(ignoreRules)), saved); err != nil {
		cancel(err)
	}
	wg.Wait()
	switch err := context.Cause(ctx); {
	case errors.Is(err, errDiffers):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

// isLink reports whether both are symlinks. Their modes differ between systems.
func isLink(a, b fs.Entry) bool {
	return a.Mode()&os.ModeSymlink != 0 && b.Mode()&os.ModeSymlink != 0
}
