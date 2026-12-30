package meta

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/tupleyai/tupley-cli/internal/engine"
)

// Session is meta/session.json.
type Session struct {
	ID            string    `json:"id"`
	Name          string    `json:"name,omitempty"`
	Agent         string    `json:"agent"`
	WorkspacePath string    `json:"workspacePath"`
	Parent        *Parent   `json:"parent"`
	CreatedAt     time.Time `json:"createdAt"`
}

// Parent says which step a fork started from.
type Parent struct {
	SessionID string `json:"sessionId"`
	Step      int    `json:"step"`
}

// Step is meta/steps/<n>.json.
type Step struct {
	Step      int               `json:"step"`
	SessionID string            `json:"sessionId"`
	Snapshots map[string]string `json:"snapshots"`
	// StatePaths describes the parts of the "agent-state" snapshot, by name.
	StatePaths     map[string]StatePath `json:"statePaths,omitempty"`
	CreatedAt      time.Time            `json:"createdAt"`
	Trigger        string               `json:"trigger"`
	ToolName       string               `json:"toolName,omitempty"`
	Coalesced      int                  `json:"coalesced"` // number of save requests this step covers
	Agent          string               `json:"agent"`
	AgentSessionID string               `json:"agentSessionId,omitempty"`
	WorkspacePath  string               `json:"workspacePath"`
	Summary        Summary              `json:"summary"`
	ChangedFiles   []string             `json:"changedFiles"`
	SkippedSecrets []string             `json:"skippedSecrets,omitempty"`
	Hooks          bool                 `json:"hooks,omitempty"` // the agent hook was installed here
	Lockfiles      map[string]string    `json:"lockfiles,omitempty"`
	Git            *Git                 `json:"git,omitempty"`
	Host           Host                 `json:"host"`
	DurationMs     int64                `json:"durationMs"`

	// Since v0.2.

	// ToolCallIDs are the calls this step was saved after, as the transcript names
	// them. The transcript in the step ends before their results; see package convo.
	ToolCallIDs []string `json:"toolCallIds,omitempty"`
	SubagentID  string   `json:"subagentId,omitempty"`  // the call was made inside this subagent
	RewoundFrom int      `json:"rewoundFrom,omitempty"` // this step is a return to that one
	Note        string   `json:"note,omitempty"`
	HookAgents  []string `json:"hookAgents,omitempty"` // all agents whose hook was installed

	// Since v0.2.2.

	// Secrets says that the workspace snapshot has the secret files, such as .env.
	Secrets bool `json:"secrets,omitempty"`

	// Since v0.3.

	// CallFrom is the latest step there was when the call of this step began. A step
	// between the two was saved while the call was running.
	CallFrom int `json:"callFrom,omitempty"`
}

// Notes of steps that Tupley makes by itself.
const (
	NoteBeforeRewind = "before rewind"
	NoteBaseline     = "before the first call"
	// Saved by the hooks that run before a call and before a prompt, if the files
	// were not as the latest step had them: somebody else changed them since.
	NoteBeforeCall   = "before a call"
	NoteBeforePrompt = "before a prompt"
)

// Before reports whether the step was saved before a call or a prompt and not after
// one. Its trigger is "manual", since older versions and the Cloud know no other.
func (s Step) Before() bool { return s.Note == NoteBeforeCall || s.Note == NoteBeforePrompt }

// StatePath says where a state snapshot came from.
type StatePath struct {
	Path  string `json:"path"`
	Agent string `json:"agent,omitempty"` // the adapter that asked for it; empty for user-configured paths
}

// Summary counts workspace files changed since the previous step.
type Summary struct {
	Added         int   `json:"added"`
	Modified      int   `json:"modified"`
	Deleted       int   `json:"deleted"`
	BytesUploaded int64 `json:"bytesUploaded"`
}

// Git is the state of the workspace repository.
type Git struct {
	Head   string `json:"head"`
	Branch string `json:"branch"`
	Dirty  bool   `json:"dirty"`
}

// Host identifies the machine that saved.
type Host struct {
	Hostname string `json:"hostname"`
	Provider string `json:"provider"`
}

// Head is meta/head.json.
type Head struct {
	Step       int       `json:"step"`
	SnapshotID string    `json:"snapshotId"` // the workspace snapshot
	UpdatedAt  time.Time `json:"updatedAt"`
	Writer     string    `json:"writer"`
}

// NewSessionID returns "ses_" followed by a ULID.
//
// It does not use ulid.Make, whose randomness comes from the clock: two processes
// that start at the same moment would get the same ID.
func NewSessionID() string {
	return "ses_" + ulid.MustNew(ulid.Now(), rand.Reader).String()
}

// ValidSessionID reports whether id is well formed. It is used in paths.
func ValidSessionID(id string) bool {
	rest, ok := strings.CutPrefix(id, "ses_")
	if !ok {
		return false
	}
	_, err := ulid.ParseStrict(rest)
	return err == nil
}

// Repo reads and writes the metadata of one session.
type Repo struct {
	Store Store
	// CacheDir keeps local copies of step records. A record that the head has
	// passed never changes. May be empty.
	CacheDir string
}

// Open returns the metadata of the session stored at sessionLoc.
func Open(ctx context.Context, sessionLoc engine.Location) (*Repo, error) {
	st, err := OpenStore(ctx, sessionLoc.Join("meta"))
	if err != nil {
		return nil, err
	}
	return &Repo{Store: st}, nil
}

func stepKey(n int) string { return fmt.Sprintf("steps/%06d.json", n) }

func (r *Repo) read(ctx context.Context, key string, v any) (version string, err error) {
	b, version, err := r.Store.Get(ctx, key)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return "", fmt.Errorf("%s is damaged: %w", key, err)
	}
	return version, nil
}

func encode(v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	return append(b, '\n'), err
}

// Session reads the session record.
func (r *Repo) Session(ctx context.Context) (Session, error) {
	var s Session
	_, err := r.read(ctx, "session.json", &s)
	return s, err
}

// CreateSession writes the session record; ErrConflict if there is one.
func (r *Repo) CreateSession(ctx context.Context, s Session) error {
	b, err := encode(s)
	if err != nil {
		return err
	}
	_, err = r.Store.PutIf(ctx, "session.json", b, "")
	return err
}

// Head returns the parsed head pointer, its version and its raw bytes. A
// session without steps has a zero Head and version "".
func (r *Repo) Head(ctx context.Context) (Head, string, []byte, error) {
	b, version, err := r.Store.Get(ctx, "head.json")
	if errors.Is(err, ErrNotFound) {
		return Head{}, "", nil, nil
	}
	if err != nil {
		return Head{}, "", nil, err
	}
	var h Head
	if err := json.Unmarshal(b, &h); err != nil {
		return Head{}, "", nil, fmt.Errorf("head.json is damaged: %w", err)
	}
	return h, version, b, nil
}

// Step reads one step record. The caller must know that the head is at step n or
// later.
func (r *Repo) Step(ctx context.Context, n int) (Step, error) {
	var s Step
	if b, err := os.ReadFile(r.cached(n)); err == nil && json.Unmarshal(b, &s) == nil && s.Step == n {
		return s, nil
	}
	s = Step{}
	b, _, err := r.Store.Get(ctx, stepKey(n))
	if err != nil {
		return s, fmt.Errorf("step %d: %w", n, err)
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("%s is damaged: %w", stepKey(n), err)
	}
	r.remember(n, b)
	return s, nil
}

func (r *Repo) cached(n int) string {
	if r.CacheDir == "" {
		return ""
	}
	return filepath.Join(r.CacheDir, filepath.FromSlash(stepKey(n)))
}

// remember keeps a local copy of a step record. Failing to is harmless.
func (r *Repo) remember(n int, b []byte) {
	p := r.cached(n)
	if p == "" || os.MkdirAll(filepath.Dir(p), 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if errors.Join(err, tmp.Close()) == nil {
		_ = os.Rename(tmp.Name(), p)
	}
}

// EncodeHead returns the exact bytes of head.json, so that a caller can
// recognise its own head after a crash.
func EncodeHead(h Head) ([]byte, error) { return encode(h) }

// Commit makes a step the head of the session: first the step record, then the
// head, which is written only if its version is still headVersion. If another
// writer got there first the result is ErrConflict and the head is untouched.
// beforeHead runs between the two writes.
//
// There may already be a record with this number, left by a save that never
// reached the head. It is replaced only if replace is set, which requires that
// the caller has just read headVersion from the storage; otherwise the result is
// ErrConflict.
func (r *Repo) Commit(ctx context.Context, s Step, head []byte, headVersion string, replace bool, beforeHead func() error) (newVersion string, err error) {
	b, err := encode(s)
	if err != nil {
		return "", err
	}
	key := stepKey(s.Step)
	var old []byte
	version, err := r.Store.PutIf(ctx, key, b, "")
	if errors.Is(err, ErrConflict) && replace {
		var oldVersion string
		if old, oldVersion, err = r.Store.Get(ctx, key); err != nil {
			return "", err
		}
		// The record belongs to a running save if the head has moved.
		if _, now, _, err := r.Head(ctx); err != nil {
			return "", err
		} else if now != headVersion {
			return "", ErrConflict
		}
		version, err = r.Store.PutIf(ctx, key, b, oldVersion)
	}
	if err != nil {
		return "", err
	}
	if err := beforeHead(); err != nil {
		return "", err
	}
	newVersion, err = r.Store.PutIf(ctx, "head.json", head, headVersion)
	if errors.Is(err, ErrConflict) && old != nil {
		// The record we replaced belonged to the writer that won. Put it back.
		if _, perr := r.Store.PutIf(ctx, key, old, version); perr != nil && !errors.Is(perr, ErrConflict) {
			return "", errors.Join(err, perr)
		}
	}
	if err != nil {
		return "", err
	}
	r.remember(s.Step, b)
	return newVersion, nil
}

// ContentHash identifies a head by its bytes.
func ContentHash(b []byte) string { return contentVersion(b) }

// ListSessions returns the IDs of the sessions below root, newest first.
func ListSessions(ctx context.Context, root engine.Location) ([]string, error) {
	st, err := OpenStore(ctx, root)
	if err != nil {
		return nil, err
	}
	names, err := st.List(ctx, "sessions")
	if err != nil {
		return nil, err
	}
	var out []string
	for i := len(names) - 1; i >= 0; i-- {
		if ValidSessionID(names[i]) {
			out = append(out, names[i])
		}
	}
	return out, nil
}
