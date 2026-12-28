package reader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
	"github.com/tupleyai/tupley-cli/internal/s3test"
)

const (
	password = "secret-password"
	claudeID = "84f301a6-e096-4ffd-92fd-7d3d904828dd"
	codexID  = "01a2b7f4-2330-7981-bc01-389c690c0456"
	prefix   = "orgs/o1/sessions/ses_1"
)

// saver writes steps the way the CLI does.
type saver struct {
	t     *testing.T
	ws    string
	state []engine.Part
	k     *engine.Kopia
	repo  *meta.Repo
	head  string
	last  meta.Step
}

func newSaver(t *testing.T, loc engine.Location) *saver {
	t.Helper()
	ctx := context.Background()
	s := &saver{t: t, ws: t.TempDir(), k: engine.NewKopia(engine.Config{CacheDir: t.TempDir()})}
	if err := s.k.Open(ctx, loc.Join("repo"), password); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.k.Close(ctx) })
	var err error
	if s.repo, err = meta.Open(ctx, loc); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *saver) write(name, content string) {
	s.t.Helper()
	p := filepath.Join(s.ws, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(content), 0o644)); err != nil {
		s.t.Fatal(err)
	}
}

func (s *saver) remove(name string) {
	s.t.Helper()
	if err := os.RemoveAll(filepath.Join(s.ws, name)); err != nil {
		s.t.Fatal(err)
	}
}

func (s *saver) snapshot(sources ...engine.Source) map[string]string {
	s.t.Helper()
	res, err := s.k.Save(context.Background(), sources, engine.SaveOptions{Previous: s.last.Snapshots})
	if err != nil {
		s.t.Fatal(err)
	}
	return res.Snapshots
}

func (s *saver) save(trigger string, edit func(*meta.Step)) meta.Step {
	s.t.Helper()
	ctx := context.Background()
	src := []engine.Source{{Name: engine.WorkspaceSource, Path: s.ws, IgnoreRules: engine.DefaultIgnores}}
	if s.state != nil {
		src = append(src, engine.Source{Name: engine.StateSource, Parts: s.state})
	}
	st := meta.Step{Step: s.last.Step + 1, Trigger: trigger, Snapshots: s.snapshot(src...), CreatedAt: time.Now()}
	if edit != nil {
		edit(&st)
	}
	b, err := meta.EncodeHead(meta.Head{Step: st.Step})
	if err == nil {
		s.head, err = s.repo.Commit(ctx, st, b, s.head, false, func() error { return s.k.Flush(ctx) })
	}
	if err != nil {
		s.t.Fatal(err)
	}
	s.last = st
	return st
}

func newService(t *testing.T, loc engine.Location) (*Service, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	s, err := New(filepath.Join(t.TempDir(), "cache"), log.New(&logs, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	s.locate = func(Request) (engine.Location, error) { return loc, nil }
	t.Cleanup(func() {
		for len(s.sessions) > 0 {
			s.drop(context.Background(), s.sessions[0])
		}
	})
	return s, &logs
}

type answer struct {
	treeResponse
	Size       int64
	Binary     bool
	Truncated  bool
	Content    string
	FromStep   int
	Step       int
	Files      []fileDiff
	Agent      string
	Complete   bool
	Messages   []Message
	Error      *Error
	entryNames string
}

func ask(t *testing.T, s *Service, event map[string]any) answer {
	t.Helper()
	e := map[string]any{"bucket": s3test.Bucket, "prefix": prefix, "region": "us-west-2", "repoPassword": password}
	maps.Copy(e, event)
	b, _ := json.Marshal(e)
	out := s.Handle(context.Background(), b)
	if len(out) > maxResponse {
		t.Errorf("the answer has %d bytes", len(out))
	}
	var a answer
	if err := json.Unmarshal(out, &a); err != nil {
		t.Fatalf("%v: %.200s", err, out)
	}
	for _, x := range a.Entries {
		size := int64(-1)
		if x.Size != nil {
			size = *x.Size
		}
		a.entryNames += fmt.Sprintf("%s:%s:%d ", x.Name, x.Type, size)
	}
	return a
}

type ev = map[string]any

// fill saves four steps: a tree, edits with a delete, binary data, no change.
func fill(s *saver) {
	s.write("README.md", "# demo\n")
	s.write("src/app.ts", "one\ntwo\nthree\n")
	s.write("src/lib/deep/x.txt", "x")
	s.write("empty", "")
	s.write(".git/HEAD", "ref: refs/heads/main\n")
	if err := os.Symlink("src/app.ts", filepath.Join(s.ws, "link")); err != nil {
		s.t.Fatal(err)
	}
	s.save("tool", nil)
	s.write("src/app.ts", "one\n<2> & \"2\"\nthree\n")
	s.write(".git/HEAD", "ref: refs/heads/other\n")
	s.write("src/new.ts", "new\n")
	s.remove("README.md")
	s.save("tool", nil)
	s.write("logo.png", "\x89PNG\x00\x01")
	s.write("latin1.txt", "caf\xe9\n")
	s.remove("src/lib")
	s.write("src/lib", "now a file\n")
	s.save("tool", nil)
	s.save("stop", nil)
}

func summary(a answer) string {
	var out []string
	for _, f := range a.Files {
		l := fmt.Sprintf("%s %s +%d -%d", f.Status, f.Path, f.Additions, f.Deletions)
		if f.Binary {
			l += " binary"
		}
		if f.Truncated {
			l += " truncated"
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

func checkFiles(t *testing.T, s *Service) {
	t.Helper()
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s:\n%s\nwant\n%s", what, got, want)
		}
	}
	a := ask(t, s, ev{"op": "tree", "step": 1})
	check("root", a.entryNames, ".git:dir:-1 README.md:file:7 empty:file:0 link:symlink:10 src:dir:-1 ")
	a = ask(t, s, ev{"op": "tree", "step": 1, "path": "/src/"})
	check("src", a.Path+" "+a.entryNames, "src app.ts:file:14 lib:dir:-1 ")
	a = ask(t, s, ev{"op": "file", "step": 1, "path": "src/app.ts", "maxBytes": 1048576})
	check("file", fmt.Sprintf("%s %d %v %v %q", a.Path, a.Size, a.Binary, a.Truncated, a.Content), `src/app.ts 14 false false "one\ntwo\nthree\n"`)
	a = ask(t, s, ev{"op": "file", "step": 2, "path": "src/app.ts", "maxBytes": 5})
	check("cut file", fmt.Sprintf("%d %v %q", a.Size, a.Truncated, a.Content), `20 true "one\n<"`)
	a = ask(t, s, ev{"op": "file", "step": 3, "path": "logo.png"})
	check("binary", fmt.Sprintf("%d %v %q", a.Size, a.Binary, a.Content), `6 true ""`)
	a = ask(t, s, ev{"op": "file", "step": 1, "path": "link"})
	check("symlink", a.Content, "src/app.ts")

	a = ask(t, s, ev{"op": "diff", "step": 1})
	check("first diff", fmt.Sprintln(a.FromStep, a.Step, a.Truncated)+summary(a), "0 1 false\nadded README.md +1 -0\nadded empty +0 -0\nadded link +1 -0\nadded src/app.ts +3 -0\nadded src/lib/deep/x.txt +1 -0\nadded .git/HEAD +1 -0")
	a = ask(t, s, ev{"op": "diff", "step": 2})
	check("diff", summary(a), "deleted README.md +0 -1\nmodified src/app.ts +1 -1\nadded src/new.ts +1 -0\nmodified .git/HEAD +1 -1")
	check("patch", a.Files[1].Patch, "@@ -1,3 +1,3 @@\n one\n-two\n+<2> & \"2\"\n three\n")
	a = ask(t, s, ev{"op": "diff", "step": 3})
	check("binary diff", summary(a), "added latin1.txt +0 -0 binary\nadded logo.png +0 -0 binary\ndeleted src/lib/deep/x.txt +0 -1\nadded src/lib +1 -0")
	a = ask(t, s, ev{"op": "diff", "step": 4})
	if a.Files == nil || len(a.Files) != 0 || a.FromStep != 3 {
		t.Errorf("no change: %+v", a)
	}
	a = ask(t, s, ev{"op": "diff", "step": 4, "fromStep": 1})
	if a.FromStep != 1 || len(a.Files) != 8 {
		t.Errorf("wide diff:\n%s", summary(a))
	}
}

func dirLocation(t *testing.T) engine.Location { return engine.Location{Dir: t.TempDir()} }

func TestFiles(t *testing.T) {
	loc := dirLocation(t)
	fill(newSaver(t, loc))
	s, logs := newService(t, loc)
	checkFiles(t, s)
	for _, private := range []string{password, "app.ts", "three"} {
		if strings.Contains(logs.String(), private) {
			t.Errorf("the log has %q:\n%s", private, logs)
		}
	}
}

func TestErrors(t *testing.T) {
	loc := dirLocation(t)
	sv := newSaver(t, loc)
	s, logs := newService(t, loc)
	code := func(want string, e ev) {
		t.Helper()
		a := ask(t, s, e)
		if a.Error == nil || a.Error.Code != want || a.Error.Message == "" {
			t.Errorf("%v: %+v, want %s", e, a.Error, want)
		}
	}
	code("not_found", ev{"op": "tree", "step": 1}) // nothing saved
	fill(sv)
	code("not_found", ev{"op": "tree", "step": 5})
	code("not_found", ev{"op": "tree", "step": 1, "path": "nope/x"})
	code("not_found", ev{"op": "tree", "step": 1, "path": "README.md/x"})
	code("bad_request", ev{"op": "tree", "step": 1, "path": "README.md"})
	code("bad_request", ev{"op": "tree", "step": 1, "path": "src/../.."})
	code("bad_request", ev{"op": "tree", "step": 0})
	code("bad_request", ev{"op": "tree", "step": "x"})
	code("bad_request", ev{"op": "delete", "step": 1})
	code("bad_request", ev{"op": "file", "step": 1})
	code("bad_request", ev{"op": "file", "step": 1, "path": "src"})
	code("bad_request", ev{"op": "file", "step": 1, "path": "empty", "maxBytes": -1})
	code("bad_request", ev{"op": "diff", "step": 1, "fromStep": -1})
	code("not_found", ev{"op": "diff", "step": 1, "fromStep": 9})
	code("not_found", ev{"op": "conversation", "step": 1})
	code("bad_request", ev{"op": "tree", "step": 1, "repoPassword": ""})
	if a := ask(t, s, ev{"op": "tree", "step": 1}); a.Error != nil {
		t.Error(a.Error)
	}
	// An open session must not serve another password.
	code("internal", ev{"op": "tree", "step": 1, "repoPassword": "wrong-guess"})
	if strings.Contains(logs.String(), "wrong-guess") {
		t.Error("a password is in the log")
	}

	real, err := New(filepath.Join(t.TempDir(), "c"), log.New(logs, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	s = real
	code("bad_request", ev{"op": "tree", "step": 1, "bucket": ""})
	code("bad_request", ev{"op": "tree", "step": 1, "prefix": "orgs/../x"})
}

func TestTooLarge(t *testing.T) {
	loc := dirLocation(t)
	sv := newSaver(t, loc)
	sv.write("escapes", strings.Repeat("\x01", 1<<20))
	sv.save("tool", nil)
	s, _ := newService(t, loc)
	if a := ask(t, s, ev{"op": "file", "step": 1, "path": "escapes"}); a.Error == nil || a.Error.Code != "too_large" {
		t.Errorf("%+v", a.Error)
	}
	// In a diff the same text is cut.
	if a := ask(t, s, ev{"op": "diff", "step": 1}); a.Error != nil || !a.Truncated {
		t.Errorf("%+v", a.Error)
	}
}

func TestDiffCaps(t *testing.T) {
	loc := dirLocation(t)
	sv := newSaver(t, loc)
	for i := range 250 {
		sv.write(fmt.Sprintf("d/%03d", i), "x\n")
	}
	sv.write(".git/a", "x\n")
	sv.save("tool", nil)
	sv.remove("d")
	sv.write("a.txt", strings.Repeat("0123456789 \"quoted\"\n", 75_000)) // 1.5 MB
	sv.write("b.txt", strings.Repeat("9876543210 \"quoted\"\n", 75_000))
	sv.write("c.txt", "small\n")
	sv.write("huge.txt", strings.Repeat("huge\n", 1<<20))
	sv.write("huge.bin", strings.Repeat("\x00", 5<<20))
	sv.save("tool", nil)
	s, _ := newService(t, loc)
	a := ask(t, s, ev{"op": "diff", "step": 1})
	if len(a.Files) != 200 || !a.Truncated || a.Files[0].Path != "d/000" || a.Files[0].Patch == "" {
		t.Errorf("%d files, truncated %v", len(a.Files), a.Truncated)
	}
	a = ask(t, s, ev{"op": "diff", "step": 2})
	total := 0
	for _, f := range a.Files {
		total += len(f.Patch)
	}
	if total > maxPatch || !a.Truncated || len(a.Files) != 200 {
		t.Errorf("%d bytes, %d files, truncated %v", total, len(a.Files), a.Truncated)
	}
	if f := a.Files[0]; f.Truncated || f.Additions != 75_000 {
		t.Errorf("a.txt: +%d truncated %v", f.Additions, f.Truncated)
	}
	if f := a.Files[1]; !f.Truncated || f.Additions != 75_000 || f.Patch == "" {
		t.Errorf("b.txt: +%d truncated %v, %d bytes", f.Additions, f.Truncated, len(f.Patch))
	} else {
		apply(t, "", f.Patch)
	}
	a = ask(t, s, ev{"op": "diff", "step": 2, "fromStep": 0})
	if got := summary(answer{Files: a.Files[3:5]}); got != "added huge.bin +0 -0 binary\nadded huge.txt +0 -0 truncated" {
		t.Error(got)
	}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func write(t *testing.T, p, content string) string {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(content), 0o600)); err != nil {
		t.Fatal(err)
	}
	return p
}

func talk(a answer) string {
	var b strings.Builder
	for _, m := range a.Messages {
		fmt.Fprintf(&b, "%d %s %s %s %.60q\n", m.Index, m.Role, m.Kind, m.ToolName, m.Text)
	}
	return b.String()
}

// upTo returns the lines of s before the first one that contains mark, and that
// line if with is set.
func upTo(s, mark string, with bool) string {
	i := strings.Index(s, mark)
	if with {
		return s[:i+strings.Index(s[i:], "\n")+1]
	}
	return s[:strings.LastIndex(s[:i], "\n")+1]
}

func TestClaudeConversation(t *testing.T) {
	loc := dirLocation(t)
	sv := newSaver(t, loc)
	home := t.TempDir()
	full := fixture(t, "claude-code.jsonl")
	main := write(t, filepath.Join(home, "p", claudeID+".jsonl"), "")
	write(t, filepath.Join(home, "p", claudeID, "subagents/agent-a1.jsonl"), full)
	write(t, filepath.Join(home, "p", "11111111-e096-4ffd-92fd-7d3d904828dd.jsonl"), `{"type":"user","message":{"content":"another session"}}`)
	sv.state = []engine.Part{{Name: "claude-projects", Path: filepath.Join(home, "p")}}
	who := func(s *meta.Step) { s.Agent, s.AgentSessionID, s.ToolName = "claude-code", claudeID, "Write" }

	// Step 1: the transcript ends with the first call. Step 2: the turn has ended.
	write(t, main, upTo(full, `"tool_result"`, false))
	sv.save("tool", who)
	s, _ := newService(t, loc)
	step1 := ask(t, s, ev{"op": "conversation", "step": 1})
	write(t, main, full+`{"type":"user","isMeta":true,"message":{"content":"not from the user"}}`+"\n"+
		`{"type":"user","isSidechain":true,"message":{"content":"subagent"}}`+"\n"+
		`{"type":"brand-new","user":1}`+"\n"+`{"type":"user","mess`)
	sv.save("stop", who)

	a := step1
	first := "0 user text  \"BUILD the demo\"\n1 assistant text  \"Step 1.\"\n" +
		"2 assistant tool_call Write \"{\\\"file_path\\\":\\\"/work/demo/hello.py\\\",\\\"content\\\":\\\"from util impo\"\n"
	if got := talk(a); got != first || a.Complete || a.Truncated || a.Agent != "claude-code" {
		t.Errorf("complete %v truncated %v\n%s", a.Complete, a.Truncated, got)
	}
	a = ask(t, s, ev{"op": "conversation", "step": 2})
	result := "3 tool tool_result Write \"File created successfully at: /work/demo/hello.py (file stat\"\n"
	got := talk(a)
	if !strings.HasPrefix(got, first+result) || !strings.HasSuffix(got, "9 tool tool_result Bash \"hello world\"\n10 assistant text  \"SCRIPT-ONE-DONE: I created hello.py and util.py and ran the \"\n") || !a.Complete {
		t.Errorf("complete %v\n%s", a.Complete, got)
	}
	if a := ask(t, s, ev{"op": "conversation", "step": 1}); talk(a) != first+result || !a.Complete {
		t.Errorf("step 1 after step 2: complete %v\n%s", a.Complete, talk(a))
	}
	if m := a.Messages[2]; m.ToolCallID != "toolu_68d744a400" || a.Messages[3].ToolCallID != m.ToolCallID || m.At != "2026-12-27T14:10:46.227Z" {
		t.Errorf("%+v", m)
	}

	// A step saved later, while the session is open, completes a tool step.
	first1 := upTo(full, "toolu_a4e5719001", false) // with the result of the first call
	write(t, main, first1+upTo(full[len(first1):], `"tool_result"`, false))
	second := func(st *meta.Step) { who(st); st.ToolCallIDs = []string{"toolu_a4e5719001"} }
	sv.save("tool", second)
	if a := ask(t, s, ev{"op": "conversation", "step": 3}); len(a.Messages) != 6 || a.Complete {
		t.Errorf("before the next step: complete %v\n%s", a.Complete, talk(a))
	}
	write(t, main, full)
	sv.save("stop", who)
	a = ask(t, s, ev{"op": "conversation", "step": 3})
	if n := len(a.Messages); n != 7 || !a.Complete || a.Messages[6].ToolCallID != "toolu_a4e5719001" {
		t.Errorf("after the next step: complete %v\n%s", a.Complete, talk(a))
	}
}

func TestCodexConversation(t *testing.T) {
	loc := dirLocation(t)
	sv := newSaver(t, loc)
	home := t.TempDir()
	full := fixture(t, "codex.jsonl")
	name := "rollout-2026-12-27T06-42-40-" + codexID + ".jsonl"
	main := write(t, filepath.Join(home, name), full)
	other := write(t, filepath.Join(home, "other"), full+full)
	sv.state = []engine.Part{
		{Name: "codex-session.2026.12.27." + name, Path: main},
		{Name: "codex-session.2026.12.27.rollout-2026-12-27T07-00-00-11111111-19fa-41d2-8238-13269b9b3ca0.jsonl", Path: other},
	}
	who := func(s *meta.Step) { s.Agent, s.AgentSessionID, s.ToolName = "codex", codexID, "Bash" }
	sv.save("stop", who)
	// The hook's ID is that of the command inside the exec call.
	const nested = "exec-8f26a4c7-435c-4678-a61c-ef300b1b0875"
	tool := func(st *meta.Step) { who(st); st.ToolCallIDs = []string{nested} }
	write(t, main, upTo(full, nested, true))
	sv.save("tool", tool)
	s, _ := newService(t, loc)
	behind := ask(t, s, ev{"op": "conversation", "step": 2})
	write(t, main, full)
	sv.save("stop", who)

	a := ask(t, s, ev{"op": "conversation", "step": 1})
	got := talk(a)
	begin := "0 user text  \"Do exactly this, one tool call at a time: 1. create util.py \"\n1 assistant text  \"I’ll run the four steps in order, one tool call at a time.\"\n2 assistant tool_call exec \"text(await tools.exec_command({cmd:`printf 'def greet(name):\"\n"
	if !strings.HasPrefix(got, begin) || len(a.Messages) != 11 || !a.Complete || a.Agent != "codex" ||
		!strings.Contains(a.Messages[7].Text, "hello world") || a.Messages[7].ToolName != "exec" || a.Messages[10].Role != "assistant" {
		t.Errorf("complete %v\n%s", a.Complete, got)
	}
	if a = behind; talk(a) != begin || a.Complete {
		t.Errorf("complete %v\n%s", a.Complete, talk(a))
	}
	if a = ask(t, s, ev{"op": "conversation", "step": 2}); len(a.Messages) != 4 || a.Messages[3].Kind != "tool_result" || !a.Complete {
		t.Errorf("complete %v\n%s", a.Complete, talk(a))
	}

	// A rollout that continues another one, from before its last answer on.
	const next = "22222222-2330-7981-bc01-389c690c0456"
	write(t, other, fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"history_base":{"thread_id":%q,"end_ordinal_exclusive":35,"end_byte_offset":1}}}`+"\n", next, codexID)+
		`{"ordinal":35,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"other way"}]}}`)
	sv.state[1].Name = "codex-session.2026.12.27.rollout-2026-12-27T08-00-00-" + next + ".jsonl"
	other2 := func(st *meta.Step) { who(st); st.AgentSessionID = next }
	sv.save("stop", other2)
	sv.state = sv.state[1:]
	sv.save("stop", other2)
	if a = ask(t, s, ev{"op": "conversation", "step": 4}); len(a.Messages) != 11 || a.Messages[10].Text != "other way" || a.Truncated {
		t.Errorf("truncated %v %+v\n%s", a.Truncated, a.Error, talk(a))
	}
	if a = ask(t, s, ev{"op": "conversation", "step": 5}); len(a.Messages) != 1 || !a.Truncated {
		t.Errorf("without the older rollout: truncated %v %+v\n%s", a.Truncated, a.Error, talk(a))
	}
}

func TestConversationCaps(t *testing.T) {
	loc := dirLocation(t)
	sv := newSaver(t, loc)
	p := filepath.Join(t.TempDir(), "p")
	sv.state = []engine.Part{{Name: "claude-projects", Path: p}}
	who := func(s *meta.Step) { s.Agent, s.AgentSessionID = "claude-code", claudeID }
	line := func(i, n int) string {
		return fmt.Sprintf(`{"type":"user","message":{"role":"user","content":"%d %s"}}`+"\n", i, strings.Repeat("é", n))
	}
	var b strings.Builder
	for i := range 4500 {
		b.WriteString(line(i, 10))
	}
	write(t, filepath.Join(p, claudeID+".jsonl"), b.String())
	sv.save("stop", who)
	b.Reset()
	for i := range 300 {
		b.WriteString(line(i, 30_000))
	}
	write(t, filepath.Join(p, claudeID+".jsonl"), b.String())
	sv.save("stop", who)
	b.Reset()
	for i := range 1200 { // 72 MB
		b.WriteString(line(i, 30_000))
	}
	write(t, filepath.Join(p, claudeID+".jsonl"), b.String())
	sv.save("stop", who)
	s, _ := newService(t, loc)
	a := ask(t, s, ev{"op": "conversation", "step": 1})
	if n := len(a.Messages); n != 2000 || !a.Truncated || a.Messages[0].Index != 2500 || !strings.HasPrefix(a.Messages[n-1].Text, "4499 ") {
		t.Errorf("%d messages, truncated %v", n, a.Truncated)
	}
	for step, last := range map[int]string{2: "299 ", 3: "1199 "} {
		a = ask(t, s, ev{"op": "conversation", "step": step})
		n := len(a.Messages)
		if n < 80 || !a.Truncated || !strings.HasPrefix(a.Messages[n-1].Text, last) {
			t.Fatalf("%d messages, truncated %v", n, a.Truncated)
		}
		if m := a.Messages[0]; len([]rune(m.Text)) != 20_000 || !m.Truncated {
			t.Errorf("%d characters, truncated %v", len([]rune(m.Text)), m.Truncated)
		}
	}
}

func s3Setup(t *testing.T) (*s3test.Server, engine.Location) {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "k")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "s")
	t.Setenv("AWS_CONFIG_FILE", "/dev/null")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")
	srv := s3test.New("orgs/")
	t.Cleanup(srv.Close)
	loc, err := engine.ParseLocation("s3://"+s3test.Bucket+"/"+prefix, srv.URL, "us-west-2")
	if err != nil {
		t.Fatal(err)
	}
	return srv, loc
}

func TestS3(t *testing.T) {
	srv, loc := s3Setup(t)
	sv := newSaver(t, loc)
	fill(sv)
	before := srv.Objects()
	srv.Refuse = func(method, _ string) bool { return method != "GET" }
	srv.TakeLog()
	s, _ := newService(t, loc)
	checkFiles(t, s)
	for _, l := range srv.TakeLog() {
		if !strings.HasPrefix(l, "GET ") && !strings.HasPrefix(l, "LIST ") {
			t.Errorf("request %s", l)
		}
	}
	after := srv.Objects()
	if !maps.EqualFunc(before, after, bytes.Equal) {
		t.Error("the bucket changed")
	}
	ask(t, s, ev{"op": "file", "step": 4, "path": "src/app.ts"})
	if l := srv.TakeLog(); len(l) != 0 {
		t.Errorf("a repeated question needs %v", l)
	}

	// A step saved later is found in the session that is open.
	srv.Refuse = nil
	sv.write("later", "later\n")
	sv.save("stop", nil)
	if a := ask(t, s, ev{"op": "file", "step": 5, "path": "later"}); a.Content != "later\n" {
		t.Errorf("%+v", a.Error)
	}
	// A failure of the storage is not a missing file, and passes.
	srv.Refuse = func(string, string) bool { return true }
	if a := ask(t, s, ev{"op": "file", "step": 6, "path": "later"}); a.Error == nil || a.Error.Code != "internal" || strings.Contains(a.Error.Message, "orgs") {
		t.Errorf("%+v", a.Error)
	}
	srv.Refuse = nil
	if a := ask(t, s, ev{"op": "file", "step": 5, "path": "later"}); a.Content != "later\n" {
		t.Errorf("after a failure: %+v", a.Error)
	}
}

func TestDiskBound(t *testing.T) {
	_, loc := s3Setup(t)
	sv := newSaver(t, loc)
	sv.write("a", "a")
	sv.save("tool", nil)
	s, _ := newService(t, loc)
	dir := s.dir
	ask(t, s, ev{"op": "tree", "step": 1})
	if len(s.sessions) != 1 || diskUse(dir) == 0 {
		t.Fatalf("%d sessions, %d bytes", len(s.sessions), diskUse(dir))
	}
	s.maxDisk = 1
	if a := ask(t, s, ev{"op": "tree", "step": 1}); a.Error != nil || len(s.sessions) != 0 || diskUse(dir) != 0 {
		t.Errorf("%+v, %d sessions, %d bytes", a.Error, len(s.sessions), diskUse(dir))
	}
}

// fakeRuntime is the Lambda runtime API with a list of events.
func fakeRuntime(t *testing.T, events [][]byte, posted func(path string, body []byte)) *httptest.Server {
	next := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, "/2018-06-01/runtime/invocation/")
		switch {
		case ok && r.Method == "GET" && rest == "next":
			if next == len(events) {
				w.WriteHeader(http.StatusGone)
				return
			}
			next++
			w.Header().Set("Lambda-Runtime-Aws-Request-Id", fmt.Sprint("req-", next))
			w.Header().Set("Lambda-Runtime-Deadline-Ms", fmt.Sprint(time.Now().Add(30*time.Second).UnixMilli()))
			w.Write(events[next-1])
		case ok && r.Method == "POST":
			var b bytes.Buffer
			b.ReadFrom(r.Body)
			posted(rest, b.Bytes())
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("%s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLambdaLoop(t *testing.T) {
	loc := dirLocation(t)
	fill(newSaver(t, loc))
	s, logs := newService(t, loc)
	event := func(op string) []byte {
		b, _ := json.Marshal(ev{"op": op, "step": 2, "path": "", "repoPassword": password})
		return b
	}
	var got []string
	srv := fakeRuntime(t, [][]byte{event("tree"), []byte("panic"), event("nope"), event("diff")}, func(p string, b []byte) {
		got = append(got, fmt.Sprintf("%s %.40s", p, b))
	})
	handle := func(ctx context.Context, b []byte) []byte {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("no deadline")
		}
		if string(b) == "panic" {
			panic("private data")
		}
		return s.Handle(ctx, b)
	}
	err := Serve(context.Background(), strings.TrimPrefix(srv.URL, "http://"), s.log, handle)
	if err == nil {
		t.Error("the loop ended without an error")
	}
	want := []string{
		`req-1/response {"path":"","entries":[{"name":".git","ty`,
		`req-2/error {"errorMessage":"the reader failed","err`,
		`req-3/response {"error":{"code":"bad_request","message"`,
		`req-4/response {"fromStep":1,"step":2,"files":[{"path":`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s", strings.Join(got, "\n"))
	}
	if strings.Contains(logs.String(), "private data") {
		t.Error("the panic value is in the log")
	}
}
