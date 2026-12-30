package app

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A save that holds the lock must not hold up the agent for longer than the limit.
func TestSaveBeforeGivesUp(t *testing.T) {
	ws := t.TempDir()
	unlock, err := lock(context.Background(), ws, true)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := (&App{}).SaveBefore(ctx, ws, Request{Trigger: TriggerBeforeCall}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("it waited %v", d)
	}
}

func TestCallFrom(t *testing.T) {
	ws := t.TempDir()
	for i := range maxStarted + 10 {
		rememberCall(ws, string(rune('A'+i)), i+1)
	}
	if n := len(startedCalls(ws)); n != maxStarted {
		t.Errorf("%d calls are remembered", n)
	}
	call := func(id string) Request { return Request{Trigger: "tool", ToolCallID: id} }
	last := string(rune('A' + maxStarted + 9))
	before := string(rune('A' + maxStarted + 8))
	if got := callFrom(ws, []Request{call(last), call("unknown"), call(before)}); got != maxStarted+9 {
		t.Errorf("from %d", got)
	}
	if got := callFrom(ws, []Request{call("A"), {Trigger: "stop"}}); got != 0 {
		t.Errorf("a forgotten call: from %d", got)
	}
}
