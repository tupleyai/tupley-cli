package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Claude Code and Codex share the same hook file shape:
//
//	{"hooks": {"<Event>": [{"matcher": "...", "hooks": [{"type": "command", ...}]}]}}
//
// The functions here edit that shape while keeping key order, number formats
// and unknown fields.

const (
	// Seconds. The agent waits for the hook, and both agents default to 600.
	hookTimeout = 120
	// Before a call or a prompt a save is only an extra, so it gets less time. When
	// it is over, both agents go on.
	beforeTimeout = 30
	// stdout must stay empty: Codex rejects plain text on Stop. The exit code
	// must never be 2, which both agents read as "block" and which is also
	// what a Go panic returns.
	hookSuffix = " save --hook >/dev/null || exit 1"
)

// AlertFdEnv is set for the hook at the end of a turn. It is the number of a file
// descriptor on which one JSON object may go to the agent, which shows its
// systemMessage to the user. stdout stays closed to everything else.
const AlertFdEnv = "TUPLEY_ALERT_FD"

// HookAgentEnv tells `tupley save --hook` which agent is calling. It comes before
// the command, so that v0.1 still recognises the line as its own.
const HookAgentEnv = "TUPLEY_HOOK_AGENT"

// hookEvent is an event to put a handler under.
type hookEvent struct {
	name    string
	matcher string // which tools; "" for all
	timeout int
}

// readOnlyTools never change a file of the workspace, so there is nothing to save
// before them. A tool that is not listed may.
var readOnlyTools = []string{
	"Read", "Glob", "Grep", "LS", "NotebookRead", "WebFetch", "WebSearch", "ToolSearch", "AskUserQuestion", "EnterPlanMode", "ExitPlanMode",
	"TodoWrite", "TaskCreate", "TaskUpdate", "TaskGet", "TaskList", "TaskOutput", "TaskStop", "BashOutput", "KillShell", // Claude Code
	"update_plan", "view_image", "request_user_input", // Codex
}

func hookCommand(agent, bin string) (string, error) {
	if bin == "" || strings.ContainsFunc(bin, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", fmt.Errorf("invalid tupley binary path %q", bin)
	}
	if !filepath.IsAbs(bin) && filepath.Base(bin) != bin {
		return "", fmt.Errorf("tupley binary must be an absolute path or a bare command name, got %q", bin)
	}
	return HookAgentEnv + "=" + agent + " " + shellQuote(bin) + hookSuffix, nil
}

// alertCommand adds the descriptor to a hook command. The end of the line stays as it
// is, so that older versions still recognise it.
func alertCommand(command string) string {
	return AlertFdEnv + "=3 " + strings.TrimSuffix(command, hookSuffix) + " 3>&1" + hookSuffix
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func isTupleyHandler(raw json.RawMessage) bool {
	var h struct {
		Command string `json:"command"`
	}
	return json.Unmarshal(raw, &h) == nil &&
		(strings.HasSuffix(h.Command, hookSuffix) || strings.TrimSpace(h.Command) == "tupley save --hook")
}

// object is a JSON object that remembers key order and leaves values untouched.
type object struct {
	keys []string
	vals map[string]json.RawMessage
}

func parseObject(raw []byte) (*object, error) {
	o := &object{vals: map[string]json.RawMessage{}}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok != json.Delim('{') {
		return nil, errors.New("expected a JSON object")
	}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		o.set(k.(string), v)
	}
	_, err = dec.Token()
	return o, err
}

func (o *object) set(k string, v json.RawMessage) {
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

func (o *object) del(k string) {
	if _, ok := o.vals[k]; !ok {
		return
	}
	delete(o.vals, k)
	for i, key := range o.keys {
		if key == k {
			o.keys = append(o.keys[:i:i], o.keys[i+1:]...)
			return
		}
	}
}

func (o *object) raw() json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(encode(k))
		b.WriteByte(':')
		b.Write(o.vals[k])
	}
	b.WriteByte('}')
	return b.Bytes()
}

// encode marshals without HTML escaping, so ">" stays readable. It is only
// used on strings, numbers and values built from them, which cannot fail.
func encode(v any) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
	return bytes.TrimSpace(b.Bytes())
}

type commandHandler struct {
	Type          string `json:"type"`
	Command       string `json:"command"`
	Timeout       int    `json:"timeout"`
	StatusMessage string `json:"statusMessage"`
}

// editHookFile puts exactly one tupley handler under each event, or removes
// all of them when command is empty. The user's own hooks keep their position:
// Codex ties hook trust to it.
func editHookFile(path string, events []hookEvent, command string) error {
	data, err := os.ReadFile(path)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	if missing && command == "" {
		return nil
	}
	if len(bytes.TrimSpace(data)) == 0 {
		data = []byte("{}")
	}
	if !json.Valid(data) {
		return fmt.Errorf("%s is not valid JSON; fix it and try again (file left unchanged)", path)
	}
	bad := func(what string) error {
		return fmt.Errorf("%s: %s has an unexpected type (file left unchanged)", path, what)
	}
	root, err := parseObject(data)
	if err != nil {
		return bad("the top level")
	}
	hooks := &object{vals: map[string]json.RawMessage{}}
	if raw, ok := root.vals["hooks"]; ok {
		if hooks, err = parseObject(raw); err != nil {
			return bad(`"hooks"`)
		}
	}

	todo := events
	if command == "" {
		todo = nil
		for _, name := range hooks.keys {
			todo = append(todo, hookEvent{name: name})
		}
	}
	changed := false
	for _, e := range todo {
		ev := e.name
		var handler json.RawMessage
		if command != "" {
			command := command
			if ev == "Stop" {
				command = alertCommand(command)
			}
			handler = encode(commandHandler{"command", command, e.timeout, "Saving Tupley checkpoint"})
		}
		var groups []json.RawMessage
		if raw, ok := hooks.vals[ev]; ok {
			if json.Unmarshal(raw, &groups) != nil {
				if command == "" {
					continue // not ours
				}
				return bad(`"hooks.` + ev + `"`)
			}
		}
		out, touched := editGroups(groups, handler, e.matcher)
		if !touched {
			continue
		}
		changed = true
		if len(out) == 0 {
			hooks.del(ev)
		} else {
			hooks.set(ev, encode(out))
		}
	}
	if !changed {
		return nil
	}
	if len(hooks.keys) == 0 {
		root.del("hooks")
	} else {
		root.set("hooks", hooks.raw())
	}
	target := path
	if r, err := filepath.EvalSymlinks(path); err == nil {
		target = r // write through a symlinked config instead of replacing it
	}
	if len(root.keys) == 0 {
		return os.Remove(target)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, root.raw(), "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	return writeAtomic(target, out.Bytes())
}

// editGroups replaces the first tupley handler with handler and drops the
// others, or appends a new group with the matcher. A nil handler removes them all. Groups it
// cannot parse are kept as they are.
func editGroups(groups []json.RawMessage, handler json.RawMessage, matcher string) (out []json.RawMessage, changed bool) {
	placed := handler == nil
	for _, g := range groups {
		obj, err := parseObject(g)
		var handlers []json.RawMessage
		if err != nil || json.Unmarshal(obj.vals["hooks"], &handlers) != nil {
			out = append(out, g)
			continue
		}
		var kept []json.RawMessage
		touched := false
		for _, h := range handlers {
			switch {
			case !isTupleyHandler(h):
				kept = append(kept, h)
			case !placed:
				placed = true
				kept = append(kept, handler)
				var a bytes.Buffer
				touched = touched || json.Compact(&a, h) != nil || !bytes.Equal(a.Bytes(), handler)
			default:
				touched = true
			}
		}
		if !touched {
			out = append(out, g)
			continue
		}
		changed = true
		if len(kept) > 0 {
			obj.set("hooks", encode(kept))
			out = append(out, obj.raw())
		}
	}
	if !placed {
		group := &object{vals: map[string]json.RawMessage{}}
		if matcher != "" {
			group.set("matcher", encode(matcher))
		}
		group.set("hooks", encode([]json.RawMessage{handler}))
		out = append(out, group.raw())
		changed = true
	}
	return out, changed
}

// writeAtomic writes through a temp file in the same directory and keeps the
// mode of an existing file.
func writeAtomic(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	mode := fs.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	f, err := os.CreateTemp(dir, ".tupley-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Chmod(mode); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// parseCommandHook reads the payload shape Claude Code and Codex share.
func parseCommandHook(agent string, stdin []byte, events map[string]string) (HookEvent, error) {
	var p struct {
		SessionID string `json:"session_id"`
		Event     string `json:"hook_event_name"`
		ToolName  string `json:"tool_name"`
		Cwd       string `json:"cwd"`
	}
	if err := json.Unmarshal(stdin, &p); err != nil {
		return HookEvent{}, fmt.Errorf("%s hook payload is not valid JSON: %w", agent, err)
	}
	trigger, ok := events[p.Event]
	if !ok {
		return HookEvent{}, fmt.Errorf("%w: %s sent %q", ErrUnsupportedEvent, agent, p.Event)
	}
	if !validSessionID(p.SessionID) {
		return HookEvent{}, fmt.Errorf("%s hook payload has a missing or invalid session_id %q", agent, p.SessionID)
	}
	ev := HookEvent{AgentSessionID: p.SessionID, Trigger: trigger, Cwd: p.Cwd}
	if trigger == TriggerTool || trigger == TriggerBeforeCall {
		if p.ToolName == "" {
			return HookEvent{}, fmt.Errorf("%s hook payload has no tool_name", agent)
		}
		ev.ToolName = p.ToolName
	}
	if trigger == TriggerBeforeCall && slices.Contains(readOnlyTools, p.ToolName) {
		return HookEvent{}, fmt.Errorf("%w: %s changes no files", ErrUnsupportedEvent, p.ToolName)
	}
	return ev, nil
}
