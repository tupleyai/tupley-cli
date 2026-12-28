package agent

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// In these transcripts every record has a short name, and the expected result is
// a list of names.
var claudeLines = map[string]string{
	"user":   `{"type":"user","message":{"role":"user","content":"go"}}`,
	"text":   `{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"ok"}]}}`,
	"think":  `{"type":"assistant","message":{"id":"m1","content":[{"type":"thinking"}]}}`,
	"think2": `{"type":"assistant","message":{"id":"m2","content":[{"type":"thinking"}]}}`,
	"A":      `{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"a"}]}}`,
	"B":      `{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"b"}]}}`,
	"C":      `{"type":"assistant","message":{"id":"m2","content":[{"type":"tool_use","id":"c"}]}}`,
	"a":      `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"a"}]}}`,
	"b":      `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"b"}]}}`,
	"c":      `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"c"}]}}`,
	"other":  `{"type":"system","subtype":"x"}`,
	"bad":    `not json`,
}

var codexLines = map[string]string{
	"turn":   `{"type":"event_msg","payload":{"type":"task_started"}}`,
	"user":   `{"type":"response_item","payload":{"type":"message","role":"user"}}`,
	"reason": `{"type":"response_item","payload":{"type":"reasoning"}}`,
	"tokens": `{"type":"event_msg","payload":{"type":"token_count"}}`,
	"A":      `{"type":"response_item","payload":{"type":"custom_tool_call","call_id":"a"}}`,
	"B":      `{"type":"response_item","payload":{"type":"function_call","call_id":"b"}}`,
	"a1":     `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"exec-1"}}}`,
	"a2":     `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"exec-2"}}}`,
	"b1":     `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"b"}}}`,
	"msg":    `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"m"}}}`,
	"a":      `{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"a"}}`,
	"b":      `{"type":"response_item","payload":{"type":"function_call_output","call_id":"b"}}`,
}

func lines(all map[string]string, names string) string {
	var b strings.Builder
	for _, n := range strings.Fields(names) {
		if all[n] == "" {
			panic(n)
		}
		b.WriteString(all[n] + "\n")
	}
	return b.String()
}

func TestCut(t *testing.T) {
	for _, c := range []struct {
		agent, name, in, calls string
		after                  string // "" if err is set
		err                    error
		before                 string // "-" if not found
	}{
		{"claude-code", "serial", "user text A a other think2 C c", "a", "user text A a", nil, "user text"},
		{"claude-code", "second message", "user text A a other think2 C c", "c", "user text A a other think2 C c", nil, "user text A a other"},
		{"claude-code", "only thinking before", "user think A a", "a", "user think A a", nil, "user"},
		{"claude-code", "parallel, other result first", "user text A B b a think2 C c", "b", "user text A B b", nil, "user text"},
		{"claude-code", "both of two", "user text A B b a think2 C c", "a b", "user text A B b a", nil, "user text"},
		{"claude-code", "no result yet", "user text A", "a", "", ErrNoResult, "user text"},
		{"claude-code", "unknown", "user text A a", "z", "", ErrNoResult, "-"},
		{"claude-code", "damaged line", "user bad text A bad a C", "a", "user bad text A bad a", nil, "user bad text"},
		{"codex", "code mode", "turn user reason A a1 a tokens reason B b1 b", "exec-1", "turn user reason A a1 a", nil, "turn user"},
		{"codex", "direct call", "turn user reason A a1 a tokens reason B b1 b", "b", "turn user reason A a1 a tokens reason B b1 b", nil, "turn user reason A a1 a"},
		{"codex", "first of two in one script", "turn user A a1 a2 a", "exec-1", "", ErrSharedResult, "turn user"},
		{"codex", "last of two in one script", "turn user A a1 a2 a", "exec-2", "turn user A a1 a2 a", nil, "turn user"},
		{"codex", "both of two in one script", "turn user A a1 a2 a", "exec-1 exec-2", "turn user A a1 a2 a", nil, "turn user"},
		{"codex", "messages do not count", "turn user A a1 msg tokens a", "exec-1", "turn user A a1 msg tokens a", nil, "turn user"},
		{"codex", "interrupted call before", "turn user B turn user A a1 a", "exec-1", "turn user B turn user A a1 a", nil, "turn user B turn user"},
		{"codex", "no output yet", "turn user A a1", "exec-1", "", ErrNoResult, "turn user"},
	} {
		t.Run(c.agent+"/"+c.name, func(t *testing.T) {
			all := claudeLines
			if c.agent == "codex" {
				all = codexLines
			}
			in, calls := lines(all, c.in), strings.Fields(c.calls)
			got, err := CutAfter(c.agent, []byte(in), calls)
			if !errors.Is(err, c.err) || err == nil && string(got) != lines(all, c.after) {
				t.Errorf("after: %v\n%s", err, got)
			}
			got, ok := CutBefore(c.agent, []byte(in), calls)
			if ok != (c.before != "-") || ok && string(got) != lines(all, c.before) {
				t.Errorf("before: %v\n%s", ok, got)
			}
		})
	}
	if _, err := CutAfter("codex", nil, nil); err != ErrNoResult {
		t.Error("no calls at all must not match everything")
	}
}

func TestUnanswered(t *testing.T) {
	for in, want := range map[string][]string{"user text A": {"a"}, "user A a": {}, "user A B a": {"b"}, "user A user text": {}} {
		if got := Unanswered("claude-code", []byte(lines(claudeLines, in))); len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Errorf("claude %s: %v", in, got)
		}
	}
	for in, want := range map[string][]string{"turn user A a1": {"a", "exec-1"}, "turn A a1 a": nil, "turn B turn user": nil} {
		if got := Unanswered("codex", []byte(lines(codexLines, in))); !reflect.DeepEqual(got, want) {
			t.Errorf("codex %s: %v", in, got)
		}
	}
}
