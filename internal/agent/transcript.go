package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// A step is saved while the agent waits for its hook, so the transcript in it
// ends with the tool call and not with the result. Transcripts only grow, so a
// later copy cut at the right line is the conversation as it was right after the
// call. The functions here find that line. SOURCES.md has the record formats.

var (
	// ErrNoResult: this copy of the transcript does not have the results (yet).
	ErrNoResult = errors.New("the transcript does not have the result of the call")
	// ErrSharedResult: the agent got one result for these calls and later ones
	// together, so no line has the one without the other.
	ErrSharedResult = errors.New("the agent got the result of the call together with those of later calls")
)

// CanCut reports whether the functions below know the agent's transcripts.
func CanCut(agentName string) bool { return agentName == "claude-code" || agentName == "codex" }

// IsTranscript reports whether a file of an agent's saved state is a transcript
// of the given conversation. Name is that of the StatePath; rel is the slash
// path below it, or "" if the StatePath is a file itself.
func IsTranscript(agentName, sessionID, name, rel string) bool {
	if !validSessionID(sessionID) {
		return false
	}
	switch agentName {
	case "claude-code":
		return (name == claudeProjects || strings.HasPrefix(name, claudeSub)) && rel == sessionID+".jsonl"
	case "codex":
		rest, ok := strings.CutPrefix(name, codexSession)
		return ok && rel == "" && (strings.HasSuffix(rest, "-"+sessionID+".jsonl") || strings.Contains(rest, "-"+sessionID+"_"))
	}
	return false
}

// ToolResultDir returns the directory, below the StatePath of a transcript, with
// tool results that were too large for the transcript, or "".
func ToolResultDir(agentName, sessionID string) string {
	if agentName == "claude-code" {
		return sessionID + "/tool-results"
	}
	return ""
}

// TaskState reports whether a StatePath holds the task list of a conversation,
// which the agent changes in place.
func TaskState(agentName, sessionID, name string) bool {
	return agentName == "claude-code" && name == claudeTasks+sessionID
}

// CutAfter returns the transcript up to and including the results of all given
// calls. The IDs are those of the hook payloads.
func CutAfter(agentName string, transcript []byte, calls []string) ([]byte, error) {
	if len(calls) == 0 {
		return nil, ErrNoResult
	}
	if agentName == "codex" {
		return codexCutAfter(transcript, calls)
	}
	left := map[string]bool{}
	for _, c := range calls {
		left[c] = true
	}
	end, err := 0, ErrNoResult
	eachLine(transcript, func(line []byte, start, next int) bool {
		for _, id := range parseClaude(line).results {
			if left[id] {
				delete(left, id)
				end = next
			}
		}
		if len(left) == 0 {
			err = nil
		}
		return err != nil
	})
	return transcript[:end:end], err
}

// CutBefore returns the transcript up to where the agent began the first of the
// given calls. ok is false if none of them is in it.
func CutBefore(agentName string, transcript []byte, calls []string) (cut []byte, ok bool) {
	if agentName == "codex" {
		return codexCutBefore(transcript, calls)
	}
	// The blocks of one message are separate lines. Go back over the other calls
	// of the message, and over its thinking if nothing else would be left of it.
	message, end := "", 0
	eachLine(transcript, func(line []byte, start, next int) bool {
		r := parseClaude(line)
		if r.message == "" {
			return true
		}
		if r.message != message || r.message == "?" {
			message, end = r.message, start
		}
		if r.text {
			end = next
		}
		ok = slices.ContainsFunc(r.calls, func(id string) bool { return slices.Contains(calls, id) })
		return !ok
	})
	if !ok {
		return nil, false
	}
	return transcript[:end:end], true
}

// Unanswered returns the IDs of the calls at the end of a transcript that have no
// result. It stands in for the IDs of steps that were saved without them.
func Unanswered(agentName string, transcript []byte) []string {
	var open []string
	if agentName == "codex" {
		var inner []string
		eachLine(transcript, func(line []byte, _, _ int) bool {
			r := parseCodex(line)
			switch {
			case r.call != "":
				open = append(open, r.call)
			case r.result != "":
				open = slices.DeleteFunc(open, func(id string) bool { return id == r.result })
				inner = nil
			case r.inner != "":
				inner = append(inner, r.inner)
			case r.newTurn:
				open, inner = nil, nil
			}
			return true
		})
		if len(open) == 0 {
			return nil
		}
		return append(open, inner...)
	}
	eachLine(transcript, func(line []byte, _, _ int) bool {
		r := parseClaude(line)
		if r.prompt {
			open = nil
		}
		open = append(open, r.calls...)
		open = slices.DeleteFunc(open, func(id string) bool { return slices.Contains(r.results, id) })
		return true
	})
	return open
}

// eachLine calls fn with every line and its place until fn returns false.
func eachLine(b []byte, fn func(line []byte, start, next int) bool) {
	for start := 0; start < len(b); {
		next := len(b)
		if i := bytes.IndexByte(b[start:], '\n'); i >= 0 {
			next = start + i + 1
		}
		if !fn(b[start:next], start, next) {
			return
		}
		start = next
	}
}

type claudeRecord struct {
	message        string // ID of an assistant message
	calls, results []string
	text           bool // the assistant said something
	prompt         bool // typed by the user
}

func parseClaude(line []byte) (r claudeRecord) {
	var e struct {
		Type    string
		Message struct {
			ID      string
			Content json.RawMessage
		}
	}
	if json.Unmarshal(line, &e) != nil || e.Type != "assistant" && e.Type != "user" {
		return r
	}
	var blocks []struct {
		Type, ID  string
		ToolUseID string `json:"tool_use_id"`
	}
	_ = json.Unmarshal(e.Message.Content, &blocks) // a plain string has no blocks
	for _, b := range blocks {
		switch {
		case e.Type == "user" && b.Type == "tool_result":
			r.results = append(r.results, b.ToolUseID)
		case e.Type == "assistant" && b.Type == "tool_use":
			r.calls = append(r.calls, b.ID)
		case b.Type == "text":
			r.text = e.Type == "assistant"
		}
	}
	if e.Type == "assistant" {
		if r.message = e.Message.ID; r.message == "" {
			r.message = "?"
		}
	}
	r.prompt = e.Type == "user" && len(r.results) == 0
	return r
}

type codexRecord struct {
	call   string // the model's call
	result string // answer to a call, by its ID
	inner  string // a finished command or edit; hook payloads have this ID
	// keep is set for records that a transcript may end with. Reasoning, for
	// example, must be followed by what it led to.
	keep    bool
	newTurn bool
}

func parseCodex(line []byte) (r codexRecord) {
	var e struct {
		Type    string
		Payload struct {
			Type   string
			CallID string `json:"call_id"`
			Item   struct{ Type, ID string }
		}
	}
	if json.Unmarshal(line, &e) != nil {
		return r
	}
	p := e.Payload
	switch {
	case e.Type == "response_item" && strings.HasSuffix(p.Type, "_output"):
		r.result, r.keep = p.CallID, true
	case e.Type == "response_item" && p.CallID != "":
		r.call = p.CallID
	case e.Type == "response_item":
		r.keep = p.Type != "reasoning"
	case e.Type == "event_msg" && p.Type == "task_started":
		r.newTurn = true
	case e.Type == "event_msg" && p.Type == "item_completed":
		switch p.Item.Type {
		case "UserMessage", "AgentMessage", "Reasoning", "Plan", "":
		default:
			r.inner = p.Item.ID
		}
	}
	return r
}

// In code mode the model makes one call, "exec", whose script runs any number of
// commands and edits. Each of those has its own hook, but the model sees only the
// output of the script. So the result of a command is the output of the call
// around it, unless the script went on to do more.
func codexCutAfter(b []byte, calls []string) ([]byte, error) {
	left := map[string]bool{}
	for _, c := range calls {
		left[c] = true
	}
	open := map[string]bool{}
	wait := map[string]bool{} // model calls whose output is still to come
	shared := false           // the script went on after the calls we want
	end, err := 0, ErrNoResult
	eachLine(b, func(line []byte, _, next int) bool {
		r := parseCodex(line)
		switch {
		case r.newTurn: // calls of an interrupted turn stay open for ever
			clear(open)
		case r.call != "":
			open[r.call] = true
			if left[r.call] {
				delete(left, r.call)
				wait[r.call] = true
			}
		case r.inner != "" && left[r.inner]:
			delete(left, r.inner)
			shared = false
			if len(open) != 1 { // cannot tell which call it belongs to
				err = ErrSharedResult
				return false
			}
			for c := range open {
				wait[c] = true
			}
		case r.inner != "" && len(wait) > 0 && len(left) == 0 && !slices.Contains(calls, r.inner) && !open[r.inner]:
			shared = true
		case r.result != "":
			delete(open, r.result)
			if wait[r.result] {
				delete(wait, r.result)
				if shared {
					err = ErrSharedResult
					return false
				}
				end = next
			}
		}
		if len(left)+len(wait) == 0 {
			err = nil
			return false
		}
		return true
	})
	return b[:end:end], err
}

func codexCutBefore(b []byte, calls []string) (cut []byte, ok bool) {
	end := 0 // after the last record worth keeping before the oldest open call
	open := map[string]int{}
	eachLine(b, func(line []byte, _, next int) bool {
		r := parseCodex(line)
		if slices.Contains(calls, r.call) && r.call != "" {
			if len(open) > 0 {
				end = oldest(open)
			}
			ok = true
			return false
		}
		if slices.Contains(calls, r.inner) && r.inner != "" {
			if len(open) > 0 {
				end = oldest(open)
				ok = true
			}
			return false
		}
		switch {
		case r.newTurn:
			clear(open)
		case r.call != "":
			open[r.call] = end
		case r.result != "":
			delete(open, r.result)
		}
		if r.keep {
			end = next
		}
		return true
	})
	if !ok {
		return nil, false
	}
	return b[:end:end], true
}

func oldest(open map[string]int) int {
	first := -1
	for _, at := range open {
		if first < 0 || at < first {
			first = at
		}
	}
	return first
}
