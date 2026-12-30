package engine

import (
	"context"
	"errors"
	"os"
	"path"
	"strings"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/ignorefs"
	"github.com/kopia/kopia/fs/virtualfs"
)

// SnapshotEntry implements Engine.
func (k *Kopia) SnapshotEntry(ctx context.Context, id, rel string) (Entry, error) {
	e, err := k.lookup(ctx, id, rel)
	if err != nil {
		return Entry{}, err
	}
	return newEntry(e), nil
}

// Mode returns the type and permission bits.
func (e Entry) Mode() os.FileMode { return e.e.Mode() }

// Excluded implements Engine. It walks down a tree that holds nothing but the
// path and the ignore files on the way to it, under the rules of a save.
func (k *Kopia) Excluded(ctx context.Context, id, rel string, ignoreRules []string, secrets bool) (bool, error) {
	names := strings.Split(rel, "/")
	for _, n := range names {
		if n == LocalDir {
			return true, nil
		}
	}
	if !secrets && isSecretName(names[len(names)-1]) {
		return true, nil
	}
	e, _, err := k.root(ctx, id)
	if err != nil {
		return false, err
	}
	ignore := make([]fs.Entry, len(names)) // the ignore file next to each name
	for i, n := range names {
		d, ok := e.(fs.Directory)
		if !ok {
			break
		}
		if ignore[i], err = d.Child(ctx, IgnoreFile); err != nil {
			if !errors.Is(err, fs.ErrEntryNotFound) {
				return false, err
			}
			ignore[i] = nil
		}
		if e, err = d.Child(ctx, n); errors.Is(err, fs.ErrEntryNotFound) {
			break
		} else if err != nil {
			return false, err
		}
	}
	var tree fs.Entry = virtualfs.StreamingFileFromReader(path.Base(rel), nil)
	for i := len(names) - 1; i >= 0; i-- {
		entries := []fs.Entry{tree}
		if ignore[i] != nil && names[i] != IgnoreFile {
			entries = append(entries, ignore[i])
		}
		name := "."
		if i > 0 {
			name = names[i-1]
		}
		tree = virtualfs.NewStaticDirectory(name, entries)
	}
	at := ignorefs.New(tree.(fs.Directory), policyTree(ignoreRules))
	for i, n := range names {
		c, err := at.Child(ctx, n)
		if errors.Is(err, fs.ErrEntryNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if i < len(names)-1 {
			at = c.(fs.Directory)
		}
	}
	return false, nil
}

// ID is the same for two files with the same content.
func (e Entry) ID() string { return objectID(e.e) }
