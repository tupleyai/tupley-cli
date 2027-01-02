package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/flock"
	"github.com/tupleyai/tupley-cli/internal/retryfs"
)

// Request asks for a save. Requests wait as files in <workspace>/.tupley/queue,
// so that a request made while a save is running is never lost: whoever holds
// the lock saves once more for everything that arrived meanwhile.
type Request struct {
	At             time.Time         `json:"at"`
	Trigger        string            `json:"trigger"`
	ToolName       string            `json:"toolName,omitempty"`
	Agent          string            `json:"agent,omitempty"` // whose hook asked
	AgentSessionID string            `json:"agentSessionId,omitempty"`
	ToolCallID     string            `json:"toolCallId,omitempty"`
	SubagentID     string            `json:"subagentId,omitempty"`
	IncludeSecrets bool              `json:"includeSecrets,omitempty"`
	StatePaths     map[string]string `json:"statePaths,omitempty"`

	note        string // for the step record
	rewoundFrom int
}

func queueDir(ws string) string { return filepath.Join(config.Dir(ws), "queue") }

// Enqueue records a request.
func Enqueue(ws string, r Request) error {
	r.At = time.Now().UTC()
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(queueDir(ws), 0o700); err != nil {
		return err
	}
	// Two processes that start at the same moment can get the same ULID.
	name := filepath.Join(queueDir(ws), fmt.Sprintf("%s-%d", ulid.Make(), os.Getpid()))
	if err := os.WriteFile(name+".tmp", b, 0o600); err != nil {
		return err
	}
	return retryfs.Rename(name+".tmp", name+".json")
}

// takeQueue removes and returns all waiting requests, oldest first.
func takeQueue(ws string) ([]Request, error) {
	entries, err := os.ReadDir(queueDir(ws))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var out []Request
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		p := filepath.Join(queueDir(ws), e.Name())
		b, err := retryfs.ReadFile(p) // the hook that wrote it may not be done with it
		if err != nil {
			return nil, err
		}
		if err := retryfs.Remove(p); err != nil {
			return nil, err
		}
		var r Request
		if json.Unmarshal(b, &r) == nil {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}

func queueEmpty(ws string) bool {
	m, _ := filepath.Glob(filepath.Join(queueDir(ws), "*.json"))
	return len(m) == 0
}

var errLocked = errors.New("another tupley process is working on this workspace")

// lock takes the workspace lock. The kernel releases it if the process dies.
func lock(ctx context.Context, ws string, wait bool) (unlock func(), err error) {
	if err := os.MkdirAll(config.Dir(ws), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(config.Dir(ws), "save.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = flock.TryLock(f)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, flock.ErrBusy) {
			f.Close()
			return nil, err
		}
		if !wait {
			f.Close()
			return nil, errLocked
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, errors.Join(errLocked, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}
