package reader

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/tupleyai/tupley-cli/internal/agent"
	"github.com/tupleyai/tupley-cli/internal/convo"
	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

const (
	maxMessages = 2000
	maxText     = 20_000 // characters
	// maxTranscript bounds the work: of a longer transcript only the end is read.
	maxTranscript = 64 << 20
	// maxWhole is the longest transcript in which the end of the step is looked
	// for, which needs all of it in memory, more than once.
	maxWhole = 32 << 20
)

// Message is one entry of a conversation, the same for all agents.
type Message struct {
	Index      int    `json:"index"` // counted from the start, also when that was cut off
	Role       string `json:"role"`  // user, assistant, tool
	Kind       string `json:"kind"`  // text, tool_call, tool_result
	Text       string `json:"text"`
	ToolName   string `json:"toolName,omitempty"`
	ToolCallID string `json:"toolCallId,omitempty"`
	At         string `json:"at,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"` // the text was cut
}

type conversationResponse struct {
	Agent     string    `json:"agent"`
	Complete  bool      `json:"complete"`
	Messages  []Message `json:"messages"`
	Truncated bool      `json:"truncated"` // messages are missing at the start
}

func conversation(ctx context.Context, s *session, r Request, rec meta.Step) (any, error) {
	if !agent.CanCut(rec.Agent) {
		return nil, errorf(CodeNotFound, "conversations of this agent cannot be shown")
	}
	id := rec.Snapshots[engine.StateSource]
	none := errorf(CodeNotFound, "step %d has no conversation", rec.Step)
	if id == "" {
		return nil, none
	}
	t := &transcript{tools: map[string]string{}}
	out := conversationResponse{Agent: rec.Agent}
	main, err := s.conversationAt(ctx, rec)
	switch {
	case err == nil:
		out.Complete = main.Complete
		err = t.read(ctx, s, rec, id, bytes.NewReader(main.Transcript.Data), int64(len(main.Transcript.Data)))
	case errors.Is(err, convo.ErrNone), errors.Is(err, errTooLong):
		// A step that does not name its session, or a very long transcript: show
		// what the step itself has.
		out.Complete = rec.Trigger != "tool" && len(rec.ToolCallIDs) == 0
		err = t.readOwn(ctx, s, rec, id)
	}
	if errors.Is(err, errNoTranscript) {
		return nil, none
	}
	if err != nil {
		return nil, err
	}
	out.Messages, out.Truncated = t.result()
	return out, nil
}

// conversationAt asks package convo, like restore and rewind do, so that all
// show the same. The result of a step's tool call is in a later step.
func (s *session) conversationAt(ctx context.Context, rec meta.Step) (convo.Conversation, error) {
	if rec.Trigger != "stop" {
		if err := s.readHead(ctx); err != nil { // there may be a later step by now
			return convo.Conversation{}, err
		}
	}
	return convo.At(ctx, stepReader{s}, snapshotFiles{s.rd}, rec, s.head)
}

type stepReader struct{ s *session }

func (r stepReader) Step(ctx context.Context, n int) (meta.Step, error) { return r.s.step(ctx, n) }

var errTooLong = errors.New("the transcript is too long to be read whole")

// snapshotFiles implements convo.Files.
type snapshotFiles struct{ rd *engine.Reader }

func (f snapshotFiles) SnapshotDir(ctx context.Context, id, dir string) ([]engine.DirItem, error) {
	entries, err := f.rd.List(ctx, id, dir)
	if errors.Is(err, engine.ErrPathNotFound) {
		return nil, engine.ErrNotInSnapshot
	}
	out := make([]engine.DirItem, len(entries))
	for i, e := range entries {
		out[i] = engine.DirItem{Name: e.Name, Dir: e.Type == engine.TypeDir, Size: e.Size}
	}
	return out, err
}

func (f snapshotFiles) SnapshotFile(ctx context.Context, id, file string) ([]byte, error) {
	e, err := f.rd.Stat(ctx, id, file)
	if errors.Is(err, engine.ErrPathNotFound) {
		return nil, engine.ErrNotInSnapshot
	}
	if err != nil {
		return nil, err
	}
	if e.Size > maxWhole {
		return nil, errTooLong
	}
	return e.Read(ctx, maxWhole)
}

// readOwn reads the transcript in the step's own snapshot.
func (t *transcript) readOwn(ctx context.Context, s *session, rec meta.Step, id string) error {
	var found []engine.Entry
	parts, err := s.rd.List(ctx, id, "")
	if err != nil {
		return err
	}
	for _, p := range parts {
		if rec.Agent == "codex" {
			if isRollout(p) && strings.Contains(p.Name, rec.AgentSessionID) {
				found = append(found, p)
			}
			continue
		}
		if p.Type != engine.TypeDir || p.Name != "claude-projects" && !strings.HasPrefix(p.Name, "claude-projects.sub-") {
			continue
		}
		files, err := s.rd.List(ctx, id, p.Name)
		if err != nil {
			return err
		}
		for _, f := range files {
			if f.Type == engine.TypeFile && strings.HasSuffix(f.Name, ".jsonl") &&
				(rec.AgentSessionID == "" || f.Name == rec.AgentSessionID+".jsonl") {
				found = append(found, f)
			}
		}
	}
	e, err := newest(found)
	if err != nil {
		return err
	}
	f, err := e.Open(ctx)
	if err != nil {
		return err
	}
	defer f.Close()
	return t.read(ctx, s, rec, id, f, e.Size)
}

// read adds the messages of a transcript. Snapshot id has the older files that a
// Codex transcript may continue.
func (t *transcript) read(ctx context.Context, s *session, rec meta.Step, id string, r io.ReadSeeker, size int64) error {
	if rec.Agent == "codex" {
		parts, err := s.rd.List(ctx, id, "")
		if err != nil {
			return err
		}
		return t.readRollout(ctx, slices.DeleteFunc(parts, func(p engine.Entry) bool { return !isRollout(p) }), r, size, 0, 0)
	}
	seen := map[string]bool{}
	partial, err := eachLine(r, size, func(line []byte) bool {
		t.claudeLine(line, seen)
		return true
	})
	t.partial = t.partial || partial
	return err
}

func isRollout(p engine.Entry) bool {
	return p.Type == engine.TypeFile && strings.HasPrefix(p.Name, "codex-session.")
}

var errNoTranscript = errors.New("no transcript in the snapshot")

// transcript collects messages and keeps the newest.
type transcript struct {
	partial bool // the start was not read
	next    int
	msgs    []Message
	tools   map[string]string // call ID -> tool name
}

func (t *transcript) add(m Message) {
	if m.Kind == "text" && strings.TrimSpace(m.Text) == "" {
		return
	}
	switch m.Kind {
	case "tool_call":
		t.tools[m.ToolCallID] = m.ToolName
	case "tool_result":
		if m.ToolName == "" {
			m.ToolName = t.tools[m.ToolCallID]
		}
	}
	m.Text, m.Truncated = cutText(m.Text, maxText)
	m.Index = t.next
	t.next++
	t.msgs = append(t.msgs, m)
	if len(t.msgs) >= 2*maxMessages {
		t.msgs = slices.Clone(t.msgs[len(t.msgs)-maxMessages:])
	}
}

func (t *transcript) result() (_ []Message, truncated bool) {
	from := max(len(t.msgs)-maxMessages, 0)
	size := 0
	for i := len(t.msgs) - 1; i >= from; i-- {
		m := t.msgs[i]
		size += jsonSize(m.Text) + jsonSize(m.ToolName) + jsonSize(m.ToolCallID) + 180
		if size > maxBody {
			from = i + 1
			break
		}
	}
	out := append([]Message{}, t.msgs[from:]...)
	return out, t.partial || t.next > len(out)
}

func cutText(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	n := 0
	for i := range s {
		if n == limit {
			return strings.Clone(s[:i]), true
		}
		n++
	}
	return s, false
}

// eachLine calls fn for the lines of a JSONL file until fn returns false. Of a
// very long file only the end is read, starting at a whole line.
func eachLine(r io.ReadSeeker, size int64, fn func([]byte) bool) (partial bool, err error) {
	if size > maxTranscript {
		if _, err := r.Seek(size-maxTranscript, io.SeekStart); err != nil {
			return false, err
		}
		partial = true
	}
	br := bufio.NewReaderSize(r, 1<<20)
	if partial {
		if _, err := br.ReadBytes('\n'); err != nil && !errors.Is(err, io.EOF) {
			return true, err
		}
	}
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 && !fn(line) {
			return partial, nil
		}
		if errors.Is(err, io.EOF) {
			return partial, nil
		}
		if err != nil {
			return partial, err
		}
	}
}

// newest returns the entry that was modified last.
func newest(entries []engine.Entry) (engine.Entry, error) {
	if len(entries) == 0 {
		return engine.Entry{}, errNoTranscript
	}
	return slices.MaxFunc(entries, func(a, b engine.Entry) int { return a.ModTime.Compare(b.ModTime) }), nil
}

// --- Claude Code ---

func (t *transcript) claudeLine(line []byte, seen map[string]bool) {
	if !bytes.Contains(line, []byte(`"user"`)) && !bytes.Contains(line, []byte(`"assistant"`)) {
		return
	}
	var e struct {
		Type      string
		UUID      string
		Timestamp string
		// Sidechain records belong to subagents. The others were written by Claude
		// Code itself, not by the user.
		IsSidechain, IsMeta, IsCompactSummary bool
		Message                               struct{ Content json.RawMessage }
	}
	if json.Unmarshal(line, &e) != nil || e.Type != "user" && e.Type != "assistant" ||
		e.IsSidechain || e.IsMeta || e.IsCompactSummary {
		return
	}
	if e.UUID != "" {
		if seen[e.UUID] {
			return
		}
		seen[e.UUID] = true
	}
	say := func(text string) {
		if e.Type == "user" && isWrapped(text, "system-reminder") {
			return
		}
		t.add(Message{Role: e.Type, Kind: "text", Text: text, At: e.Timestamp})
	}
	var text string
	if json.Unmarshal(e.Message.Content, &text) == nil {
		say(text)
		return
	}
	var blocks []struct {
		Type      string
		Text      string
		ID        string
		Name      string
		Input     json.RawMessage
		ToolUseID string `json:"tool_use_id"`
		Content   json.RawMessage
	}
	if json.Unmarshal(e.Message.Content, &blocks) != nil {
		return
	}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			say(b.Text)
		case "image":
			say("[image]")
		case "tool_use":
			t.add(Message{Role: "assistant", Kind: "tool_call", Text: compactJSON(b.Input), ToolName: b.Name, ToolCallID: b.ID, At: e.Timestamp})
		case "tool_result":
			t.add(Message{Role: "tool", Kind: "tool_result", Text: contentText(b.Content), ToolCallID: b.ToolUseID, At: e.Timestamp})
		}
	}
}

func isWrapped(s, tag string) bool {
	s = strings.TrimSpace(s)
	return strings.HasPrefix(s, "<"+tag+">") && strings.HasSuffix(s, "</"+tag+">")
}

func compactJSON(raw json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return ""
	}
	return b.String()
}

// contentText joins the text of a string or a list of content items, which both
// agents use for tool results.
func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var items []struct {
		Type, Text string
		ToolName   string `json:"tool_name"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return ""
	}
	var parts []string
	for _, c := range items {
		switch c.Type {
		case "text", "input_text", "output_text":
			parts = append(parts, c.Text)
		case "image", "input_image":
			parts = append(parts, "[image]")
		case "input_audio":
			parts = append(parts, "[audio]")
		case "tool_reference":
			parts = append(parts, c.ToolName)
		}
	}
	return joinLines(parts)
}

func joinLines(parts []string) string {
	var b strings.Builder
	for _, p := range parts {
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
		b.WriteString(p)
	}
	return b.String()
}

// --- Codex ---

// readRollout reads a rollout, after the part of an older one that it continues.
// Its records keep the whole history, also after a compaction. Ordinals from
// before (if not 0) on are left out.
func (t *transcript) readRollout(ctx context.Context, parts []engine.Entry, r io.ReadSeeker, size, before int64, depth int) error {
	var baseErr error
	first := true
	partial, err := eachLine(r, size, func(line []byte) bool {
		if first {
			first = false
			baseErr = t.readBase(ctx, parts, line, depth)
		}
		t.codexLine(line, before)
		return baseErr == nil
	})
	t.partial = t.partial || partial
	return errors.Join(err, baseErr)
}

// readBase reads what a rollout with this first line continues, if anything.
func (t *transcript) readBase(ctx context.Context, parts []engine.Entry, line []byte, depth int) error {
	var head struct {
		Type    string
		Payload struct {
			Base struct {
				ThreadID            string `json:"thread_id"`
				EndOrdinalExclusive int64  `json:"end_ordinal_exclusive"`
			} `json:"history_base"`
		}
	}
	if json.Unmarshal(line, &head) != nil || head.Type != "session_meta" || head.Payload.Base.ThreadID == "" {
		return nil
	}
	base := head.Payload.Base
	if base.EndOrdinalExclusive <= 0 {
		return nil
	}
	var found []engine.Entry
	for _, p := range parts {
		if strings.Contains(p.Name, base.ThreadID) {
			found = append(found, p)
		}
	}
	e, err := newest(found)
	if err != nil || depth == 8 {
		t.partial = true // the older rollout was not saved
		return nil
	}
	f, err := e.Open(ctx)
	if err != nil {
		return err
	}
	defer f.Close()
	return t.readRollout(ctx, parts, f, e.Size, base.EndOrdinalExclusive, depth+1)
}

func (t *transcript) codexLine(line []byte, before int64) {
	if !bytes.Contains(line, []byte(`"response_item"`)) {
		return
	}
	var e struct {
		Type      string
		Timestamp string
		Ordinal   int64
		Payload   struct {
			Type      string
			Role      string
			Name      string
			Namespace string
			CallID    string `json:"call_id"`
			Input     string
			Arguments string
			Output    json.RawMessage
			Content   []struct{ Type, Text string }
			Meta      struct {
				Kinds []string `json:"content_item_kinds"`
			} `json:"internal_chat_message_metadata_passthrough"`
		}
	}
	if json.Unmarshal(line, &e) != nil || e.Type != "response_item" || before > 0 && e.Ordinal >= before {
		return
	}
	p := e.Payload
	name := p.Name
	if p.Namespace != "" && p.Namespace != "functions" {
		name = p.Namespace + "." + p.Name
	}
	switch p.Type {
	case "message":
		if p.Role != "user" && p.Role != "assistant" {
			return // instructions
		}
		var texts []string
		for i, item := range p.Content {
			kind := ""
			if i < len(p.Meta.Kinds) {
				kind = p.Meta.Kinds[i]
			}
			if p.Role == "user" && !fromUser(kind, item.Text) {
				continue
			}
			switch item.Type {
			case "input_text", "output_text":
				texts = append(texts, item.Text)
			case "input_image":
				texts = append(texts, "[image]")
			}
		}
		t.add(Message{Role: p.Role, Kind: "text", Text: joinLines(texts), At: e.Timestamp})
	case "custom_tool_call", "function_call":
		t.add(Message{Role: "assistant", Kind: "tool_call", Text: p.Input + p.Arguments, ToolName: name, ToolCallID: p.CallID, At: e.Timestamp})
	case "custom_tool_call_output", "function_call_output":
		t.add(Message{Role: "tool", Kind: "tool_result", Text: contentText(p.Output), ToolName: name, ToolCallID: p.CallID, At: e.Timestamp})
	}
}

// fromUser tells what the user wrote from what Codex adds in the user's name.
// Newer versions label the items.
func fromUser(kind, text string) bool {
	if strings.HasPrefix(kind, "user.") {
		return true
	}
	if kind != "" && kind != "unknown" {
		return false
	}
	text = strings.TrimSpace(text)
	return !strings.HasPrefix(text, "<environment_context>") && !strings.HasPrefix(text, "<user_instructions>") &&
		!strings.HasPrefix(text, "# AGENTS.md instructions")
}
