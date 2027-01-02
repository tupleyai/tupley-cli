// Package engine stores and restores snapshots. It is the only package that
// knows about Kopia; everything else talks to the Engine interface.
package engine

import (
	"context"
	"errors"
)

// Engine is one encrypted snapshot repository, holding one session.
type Engine interface {
	// Open opens the repository at loc, creating it first if needed (unless the
	// engine was configured as read-only).
	Open(ctx context.Context, loc Location, password string) error
	// Save snapshots every source and returns one snapshot ID per source name.
	Save(ctx context.Context, sources []Source, opts SaveOptions) (SaveResult, error)
	// CopyFrom copies snapshots (source name -> snapshot ID) out of another open
	// repository into this one. Used by fork; no data touches the local disk.
	CopyFrom(ctx context.Context, src Engine, snapshots map[string]string) (SaveResult, error)
	// Restore writes one snapshot to disk. Targets maps a source name to an
	// absolute path; the entry matching the snapshot's own source name is used.
	// For a source made of parts the keys are "source/part", one for each part.
	Restore(ctx context.Context, snapshotID string, targets map[string]string, opts RestoreOptions) error
	// Revert makes the directory target match a snapshot, in place.
	Revert(ctx context.Context, snapshotID, target string, opts RevertOptions) (RevertResult, error)
	// Unchanged reports whether a save of target would find every file as the snapshot
	// has it, going by names, sizes, times and modes. False means "maybe not".
	Unchanged(ctx context.Context, snapshotID, target string, ignoreRules []string, secrets bool) (bool, error)
	// SnapshotDir lists a directory of a snapshot, "" for its root. The error is
	// ErrNotInSnapshot if there is none.
	SnapshotDir(ctx context.Context, snapshotID, dir string) ([]DirItem, error)
	// SnapshotFile reads a file of a snapshot.
	SnapshotFile(ctx context.Context, snapshotID, file string) ([]byte, error)
	// SnapshotEntry finds a file, directory or symlink of a snapshot. Symlinks are
	// not followed. The error is ErrNotInSnapshot if there is none.
	SnapshotEntry(ctx context.Context, snapshotID, rel string) (Entry, error)
	// Excluded reports whether a save would leave out a file at rel, by the ignore
	// files that the snapshot has. Secrets says that saves include secret files.
	Excluded(ctx context.Context, snapshotID, rel string, ignoreRules []string, secrets bool) (bool, error)
	// Diff lists files that differ between two snapshots. An empty fromID means
	// "nothing", so every file in toID is reported as added.
	Diff(ctx context.Context, fromID, toID string) ([]Change, error)
	// Flush waits until everything saved so far is stored. A snapshot counts only
	// after that.
	Flush(ctx context.Context) error
	Close(ctx context.Context) error
}

// ErrBadPassword means the repository exists but the passphrase does not open it.
var ErrBadPassword = errors.New("wrong repository passphrase")

// ErrSource means that the files to save could not be read.
var ErrSource = errors.New("cannot read the files to save")

// ErrNoRepository means there is no repository at the location and the engine is
// not allowed to create one.
var ErrNoRepository = errors.New("no snapshot repository at this location")

// Source is a directory to snapshot, or a set of named parts.
type Source struct {
	Name string // logical name, e.g. "workspace"
	Path string // absolute path; empty when Parts is used
	// IgnoreRules are gitignore-style patterns. When non-nil, .tupleyignore files
	// inside the source are honoured too, and may override these rules.
	IgnoreRules []string
	Parts       []Part
	// IncludeSecrets saves the secret files of this source too.
	IncludeSecrets bool
}

// Part is a file or directory that is stored under its own name.
type Part struct {
	Name string
	Path string
	// Exclude hides files inside the part by base name. May be nil.
	Exclude func(name string) bool
}

// SaveOptions controls a Save.
type SaveOptions struct {
	// Previous maps source names to the snapshot saved last time. Files whose
	// size, mtime, mode and owner did not change since are not read again.
	Previous map[string]string
	// IncludeSecrets saves the secret files of every source. A source can also
	// ask for its own.
	IncludeSecrets bool
}

// SaveResult describes a finished Save.
type SaveResult struct {
	Snapshots      map[string]string
	BytesUploaded  int64
	SkippedSecrets []string // "path", or "part:path" inside a part
}

// RestoreOptions controls a Restore.
type RestoreOptions struct {
	// Prune deletes files that are in the target but not in the snapshot. Files
	// that a save would have skipped (ignored paths, secrets) are kept.
	Prune       bool
	IgnoreRules []string // used by Prune, same meaning as in Source
	// NotWritten is called for what this system cannot hold, with the name of the
	// source or the part. Everything else is restored. May be nil.
	NotWritten func(source string, n NotWritten)
}

// Change is one file-level difference.
type Change struct {
	Path string `json:"path"`
	Kind string `json:"kind"` // Added, Modified or Deleted
	Size int64  `json:"size"`
	// ID is the same for two files with the same content. Only Diff sets it: for a
	// deleted file it is that of the old content, else that of the new.
	ID string `json:"-"`
}

// Kinds of Change.
const (
	Added    = "added"
	Modified = "modified"
	Deleted  = "deleted"
)

// WorkspaceSource is the name of the source holding the workspace.
const WorkspaceSource = "workspace"

// StateSource is the name of the source holding agent state, one part per path.
const StateSource = "agent-state"

// IgnoreFile is the per-directory ignore file, in gitignore syntax.
const IgnoreFile = ".tupleyignore"

// LocalDir is Tupley's own directory. It can hold the repository passphrase, so
// it is never part of a snapshot, at any depth.
const LocalDir = ".tupley"

// DefaultIgnores are skipped in the workspace unless .tupleyignore negates them.
var DefaultIgnores = []string{
	"node_modules/", ".venv/", "venv/", "__pycache__/", ".cache/", ".next/cache/",
	"target/", ".gradle/", ".terraform/", "*.pyc", ".DS_Store",
}
