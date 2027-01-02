package cli_test

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tupleyai/tupley-cli/internal/meta"
)

// These tests run the real agent programs against a scripted model on the loopback
// interface, with an empty home directory and a dummy key. They check what no
// hand-written transcript can: that the agent accepts a conversation that was cut,
// and what it then sends to the model.
//
//	TUPLEY_TEST_CLAUDE=$(which claude) TUPLEY_TEST_CODEX=$(which codex) go test -run RealAgent ./internal/cli
//
// OpenCode 2.x with TUPLEY_TEST_OPENCODE, by the full path of the program.

// The script: one round per entry, one command per call. A "+" joins commands
// that run in one round.
var script = [][]string{
	{`echo 1 > one; echo 1 > one-b; echo OUT-"1"`},
	{`echo 2 > one; mkdir d; echo 2 > d/two; echo OUT-"2"`},
	{`rm one-b; echo 3 > three; echo OUT-"3"`, `sleep 0.3; echo 4 > four; echo OUT-"4"`},
	{`echo 5 > one; echo OUT-"5"`},
}

// cleanUp is another round, only for a prompt with CLEAN-UP in it.
const cleanUp = 100

func commands(round int) []string {
	switch {
	case round < len(script):
		return script[round]
	case round == len(script)-1+cleanUp:
		return []string{`rm three; echo OUT-"6"`}
	}
	return nil
}

type model struct {
	mu   sync.Mutex
	last string // body of the latest request
	// shell is the tool that runs a command, if it is not that of Claude Code, and
	// tools the names that the agent offered last.
	shell string
	tools []string
	// arrived is closed when a request with HOLD-ON comes in, which then waits for
	// release. Once only: later requests have that prompt in their history.
	arrived, release chan struct{}
}

// hold keeps the agent waiting for its model, so that it can be looked at while it runs.
func (m *model) hold(body string) {
	m.mu.Lock()
	arrived, release := m.arrived, m.release
	if arrived == nil || !strings.Contains(body, "HOLD-ON") {
		m.mu.Unlock()
		return
	}
	m.arrived = nil
	m.mu.Unlock()
	close(arrived)
	<-release
}

func (m *model) round(body string, r *http.Request) (n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last = body
	if strings.Contains(body, "CLEAN-UP") {
		if strings.Contains(body, "OUT-6") {
			return len(script)
		}
		return len(script) - 1 + cleanUp
	}
	if strings.Contains(body, "NO-TOOLS") {
		return len(script)
	}
	// Which outputs has it seen? The commands themselves do not contain these.
	for i, seen := range []string{"OUT-1", "OUT-2", "OUT-4", "OUT-5"} {
		if strings.Contains(body, seen) {
			n = i + 1
		}
	}
	return n
}

func (m *model) saw() (seen []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := 1; i <= 5; i++ {
		if s := fmt.Sprint("OUT-", i); strings.Contains(m.last, s) {
			seen = append(seen, s)
		}
	}
	return seen
}

func events(w http.ResponseWriter, list ...obj) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range list {
		b, _ := json.Marshal(e)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], b)
	}
}

func (m *model) claude(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	if !strings.HasSuffix(r.URL.Path, "/v1/messages") {
		fmt.Fprint(w, `{"input_tokens":10}`)
		return
	}
	m.hold(string(b))
	var req struct {
		Model string
		Tools []struct{ Name string }
	}
	_ = json.Unmarshal(b, &req)
	content := []obj{{"type": "text", "text": "All done."}}
	shell := cmp.Or(m.shell, "Bash")
	if len(req.Tools) > 0 {
		m.mu.Lock()
		m.tools = nil
		for _, t := range req.Tools {
			m.tools = append(m.tools, t.Name)
		}
		m.mu.Unlock()
		if n := m.round(string(b), r); commands(n) != nil {
			content = []obj{{"type": "text", "text": "Next."}}
			for i, c := range commands(n) {
				content = append(content, obj{"type": "tool_use", "id": fmt.Sprintf("toolu_%d_%d", n, i), "name": shell, "input": obj{"command": c, "description": "x"}})
			}
		}
	}
	stop := "end_turn"
	if len(content) > 1 {
		stop = "tool_use"
	}
	list := []obj{{"type": "message_start", "message": obj{"id": "msg_" + fmt.Sprint(len(b)), "type": "message", "role": "assistant", "model": req.Model,
		"content": []any{}, "stop_reason": nil, "usage": obj{"input_tokens": 1, "output_tokens": 1}}}}
	for i, c := range content {
		start, delta := obj{"type": "text", "text": ""}, obj{"type": "text_delta", "text": c["text"]}
		if c["type"] == "tool_use" {
			in, _ := json.Marshal(c["input"])
			start = obj{"type": "tool_use", "id": c["id"], "name": c["name"], "input": obj{}}
			delta = obj{"type": "input_json_delta", "partial_json": string(in)}
		}
		list = append(list, obj{"type": "content_block_start", "index": i, "content_block": start},
			obj{"type": "content_block_delta", "index": i, "delta": delta}, obj{"type": "content_block_stop", "index": i})
	}
	events(w, append(list, obj{"type": "message_delta", "delta": obj{"stop_reason": stop}, "usage": obj{"output_tokens": 1}}, obj{"type": "message_stop"})...)
}

func (m *model) codex(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	if r.Method != "POST" {
		http.NotFound(w, r)
		return
	}
	m.hold(string(b))
	item := obj{"type": "message", "id": "msg_1", "role": "assistant", "content": []any{obj{"type": "output_text", "text": "All done.", "annotations": []any{}}}}
	if n := m.round(string(b), r); commands(n) != nil {
		js := ""
		for _, c := range commands(n) {
			q, _ := json.Marshal(c)
			js += "text(await tools.exec_command({cmd:" + string(q) + "}));"
		}
		item = obj{"type": "custom_tool_call", "id": "ctc_1", "call_id": fmt.Sprintf("call_%d_%d", n, len(b)), "namespace": "functions", "name": "exec", "input": js}
	}
	events(w, obj{"type": "response.created", "response": obj{"id": "r"}}, obj{"type": "response.output_item.done", "output_index": 0, "item": item},
		obj{"type": "response.completed", "response": obj{"id": "r", "usage": obj{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}})
}

// tomlKey quotes a path as a TOML key. A Windows path has backslashes, which only a
// literal string leaves alone.
func tomlKey(p string) string {
	if strings.Contains(p, `\`) && !strings.Contains(p, "'") {
		return "'" + p + "'"
	}
	return `"` + p + `"`
}

func TestRealAgent(t *testing.T) {
	t.Run("opencode", realOpenCode)
	for _, agent := range []string{"claude-code", "codex"} {
		t.Run(agent, func(t *testing.T) {
			env := map[string]string{"claude-code": "TUPLEY_TEST_CLAUDE", "codex": "TUPLEY_TEST_CODEX"}[agent]
			program := os.Getenv(env)
			if program == "" {
				t.Skip("set " + env + " to the program")
			}
			mod := &model{}
			handler := mod.claude
			if agent == "codex" {
				handler = mod.codex
			}
			srv := httptest.NewServer(http.HandlerFunc(handler))
			defer srv.Close()

			m := newMachine(t)
			ws := tempDir(t)
			m.env = []string{"CLAUDE_PROJECT_DIR=", "CLAUDE_CONFIG_DIR=" + m.home + "/.claude", "CODEX_HOME=" + m.home + "/.codex",
				"ANTHROPIC_BASE_URL=" + srv.URL, "ANTHROPIC_API_KEY=dummy", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "FAKEKEY=dummy",
				"HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=", "http_proxy=", "https_proxy=", "all_proxy="}
			for _, d := range []string{".claude", ".codex"} {
				os.Mkdir(filepath.Join(m.home, d), 0o700)
			}
			m.ok(ws, "init", "--agent", agent)
			start := files(t, ws)
			command := func(prompt, resume string, more ...string) *exec.Cmd {
				args := append([]string{"-p", prompt, "--model", "claude-sonnet-4-5", "--allowedTools", "Bash"}, more...)
				if resume != "" {
					args = append(args, "--resume", resume)
				}
				if agent == "codex" {
					args = []string{"exec", "-C", ws, "--skip-git-repo-check", "-s", "danger-full-access", "-c", `approval_policy="never"`,
						"-c", "model_provider=fake", "-c", `model_providers.fake={name="fake",base_url="` + srv.URL + `/v1",wire_api="responses",env_key="FAKEKEY"}`,
						"--dangerously-bypass-hook-trust", "-c", `projects={` + tomlKey(ws) + `={trust_level="trusted"}}`}
					if resume != "" {
						args = append(args, "resume", resume)
					}
					args = append(append(args, more...), prompt)
				}
				cmd := exec.Command(program, args...)
				cmd.Dir = ws
				for _, kv := range os.Environ() {
					if n, _, _ := strings.Cut(strings.ToUpper(kv), "="); !strings.HasPrefix(n, "TUPLEY_") && !strings.HasPrefix(n, "CLAUDE") && !strings.HasPrefix(n, "ANTHROPIC") && !strings.HasPrefix(n, "CODEX") && n != "HOME" && n != "USERPROFILE" {
						cmd.Env = append(cmd.Env, kv)
					}
				}
				cmd.Env = append(append(cmd.Env, homeEnv(m.home)...), m.env...)
				return cmd
			}
			run := func(prompt, resume string, more ...string) string {
				t.Helper()
				out, err := command(prompt, resume, more...).CombinedOutput()
				if err != nil {
					t.Fatalf("%s: %v\n%s", program, err, out)
				}
				return string(out)
			}
			run("Do the work.", "")
			steps := rewindSteps(t, m, ws)
			var id string
			tools := 0
			for _, s := range steps {
				t.Logf("step %d %s %v %v %s", s.Step, s.Trigger, s.ToolCallIDs, s.ChangedFiles, s.SubagentID)
				if s.Trigger == "tool" {
					tools++
					if s.CallFrom == 0 { // the hook before it did not run, or with another ID
						t.Errorf("step %d does not know when its call began", s.Step)
					}
					id = s.AgentSessionID
				}
			}
			if tools < 4 || steps[len(steps)-1].Trigger != "stop" {
				b, _ := os.ReadFile(filepath.Join(m.home, ".tupley/logs/hook.log"))
				t.Fatalf("%d tool steps\n%s", tools, b)
			}

			// check resumes the agent and compares its memory with the files.
			check := func(what string, want ...string) {
				t.Helper()
				for n, name := range map[int]string{1: "one", 2: "d/two", 3: "three", 4: "four"} {
					_, err := os.Stat(filepath.Join(ws, name))
					if (err == nil) != slices.Contains(want, fmt.Sprint("OUT-", n)) {
						t.Errorf("%s: %s exists: %v", what, name, err == nil)
					}
				}
				run("NO-TOOLS: what did you do?", id)
				if got := mod.saw(); !slices.Equal(got, want) {
					t.Errorf("%s: the model was sent the results %v, want %v", what, got, want)
				}
			}
			m.ok(ws, "undo", "--yes")
			check("undo", "OUT-1", "OUT-2", "OUT-3", "OUT-4")
			m.ok(ws, "rewind", "3", "--yes")
			check("rewind to the second call", "OUT-1", "OUT-2")
			m.ok(ws, "rewind", "2", "--yes")
			check("rewind to the first call", "OUT-1")
			out := m.ok(ws, "rewind", "1", "--yes")
			now := files(t, ws)
			sameTree(t, "rewind to the start", now, start)
			check("rewind to the start")
			t.Log(out)

			// The first of two calls that ran at the same time.
			out = m.ok(ws, "rewind", "4", "--yes")
			t.Log(out)
			if agent == "claude-code" && !strings.Contains(out, "conversation at step 4") || agent == "codex" && !strings.Contains(out, "one script") {
				t.Errorf("rewind to one of two calls says:\n%s", out)
			}
			run("NO-TOOLS: what did you do?", id)
			if got := mod.saw(); agent == "claude-code" && !slices.Equal(got, []string{"OUT-1", "OUT-2", "OUT-3"}) || agent == "codex" && !slices.Equal(got, []string{"OUT-1", "OUT-2"}) {
				t.Errorf("one of two calls: the model was sent %v", got)
			}

			// An edit by hand is saved before the agent gets the next prompt.
			write(t, filepath.Join(ws, "one"), "by hand", 0o644)
			run("NO-TOOLS: go on", id)
			steps = rewindSteps(t, m, ws)
			if i := slices.IndexFunc(steps, func(s meta.Step) bool { return s.Note == meta.NoteBeforePrompt }); i < 0 || !slices.Equal(steps[i].ChangedFiles, []string{"one"}) {
				t.Errorf("no step before the prompt: %s", notes(steps))
			}

			// The alert. "three" is not in Git. Claude Code gives it to the reader of its
			// events; "codex exec" takes it and shows it nowhere, so look at the log. The
			// interactive programs of both show it, which this test does not see.
			alerts := func(prompt string) int {
				t.Helper()
				events, log := []string{"--output-format", "stream-json", "--verbose", "--include-hook-events"}, filepath.Join(m.home, ".tupley/logs/hook.log")
				if agent == "codex" {
					events = nil
				}
				before := strings.Count(read(t, log), "disappeared during this turn: three.")
				out := run(prompt, id, events...)
				n := strings.Count(read(t, log), "disappeared during this turn: three.") - before
				if agent == "claude-code" && (n > 0) != strings.Contains(out, "disappeared during this turn: three.") {
					t.Errorf("%d alerts in the log, but the output is\n%s", n, out)
				}
				return n
			}
			write(t, filepath.Join(ws, "three"), "back", 0o644)
			off := alerts("NO-TOOLS: go on")
			m.ok(ws, "hooks", "install", "--agent", agent, "--alert")
			if on, next := alerts("CLEAN-UP please"), alerts("NO-TOOLS: go on"); off != 0 || on != 1 || next != 0 {
				t.Errorf("%d alerts while off, %d for the turn that deleted a file, %d for the next one", off, on, next)
			}

			// While the real program waits for its model, undo sees it and refuses.
			arrived, release := make(chan struct{}), make(chan struct{})
			mod.mu.Lock()
			mod.arrived, mod.release = arrived, release
			mod.mu.Unlock()
			waiting := command("NO-TOOLS HOLD-ON: go on", id)
			var output bytes.Buffer
			waiting.Stdout, waiting.Stderr = &output, &output
			if err := waiting.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan error, 1)
			go func() { exited <- waiting.Wait() }()
			name := strings.TrimSuffix(agent, "-code")
			select {
			case <-arrived:
				before := files(t, ws)
				r := m.exec(ws, "", "undo", "--yes")
				t.Logf("undo while %s runs: exit %d: %s", name, r.code, strings.TrimSpace(r.err))
				if r.code != 1 || !strings.Contains(r.err, name+" (process ") {
					t.Errorf("undo did not see the running %s: %+v", name, r)
				}
				sameTree(t, "a refused undo", files(t, ws), before)
			case err := <-exited:
				t.Errorf("%s ended before it asked its model: %v\n%s", program, err, output.String())
				exited <- err
			case <-time.After(2 * time.Minute):
				t.Errorf("%s did not ask its model", program)
			}
			close(release)
			if err := <-exited; err != nil {
				t.Errorf("%s: %v\n%s", program, err, output.String())
			}
		})
	}
}

// realOpenCode is shorter than the others, because undo and rewind leave the conversation
// of OpenCode alone. It works, loses its machine and resumes on another one.
func realOpenCode(t *testing.T) {
	program := os.Getenv("TUPLEY_TEST_OPENCODE")
	if program == "" {
		t.Skip("set TUPLEY_TEST_OPENCODE to the program")
	}
	mod := &model{shell: "shell"}
	srv := httptest.NewServer(http.HandlerFunc(mod.claude))
	defer srv.Close()
	store := filepath.Join(tempDir(t), "store")
	computer := func() *machine {
		m := newMachine(t)
		config := filepath.Join(m.home, ".config")
		m.env = []string{"XDG_CONFIG_HOME=" + config, "XDG_DATA_HOME=" + filepath.Join(m.home, "data"), "XDG_STATE_HOME=" + filepath.Join(m.home, "state"),
			"XDG_CACHE_HOME=" + filepath.Join(m.home, "cache"), "TUPLEY_OPENCODE_BIN=" + program, "TUPLEY_PASSPHRASE=not-a-secret-only-a-test", "FAKEKEY=dummy",
			"HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=", "http_proxy=", "https_proxy=", "all_proxy="}
		settings, _ := json.Marshal(obj{"update": "disable",
			"permissions": []any{obj{"action": "*", "resource": "*", "effect": "allow"}},
			"providers": obj{"fake": obj{"name": "Fake", "env": []string{"FAKEKEY"}, "package": "@opencode/ai/providers/anthropic-compatible",
				"settings": obj{"baseURL": srv.URL + "/v1", "apiKey": "dummy"}, "models": obj{"scripted": obj{"name": "Scripted"}}}}})
		write(t, filepath.Join(config, "opencode/opencode.json"), string(settings), 0o600)
		// Without this, the export in the plugin starts a service that outlives the test.
		write(t, filepath.Join(config, "opencode/service.json"), `{"disabled":true}`, 0o600)
		return m
	}
	opencode := func(m *machine, ws string, args ...string) string {
		t.Helper()
		cmd := exec.Command(program, args...)
		cmd.Dir = ws
		for _, kv := range os.Environ() {
			if n, _, _ := strings.Cut(strings.ToUpper(kv), "="); !strings.HasPrefix(n, "TUPLEY_") && !strings.HasPrefix(n, "OPENCODE") && !strings.HasPrefix(n, "XDG_") && n != "HOME" && n != "USERPROFILE" {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		cmd.Env = append(append(cmd.Env, homeEnv(m.home)...), m.env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", program, args, err, out)
		}
		return string(out)
	}
	run := []string{"run", "--standalone", "--auto", "--model", "fake/scripted"}

	m, ws := computer(), tempDir(t)
	session := m.init(ws, "--agent", "opencode", "--dir", store)
	out := opencode(m, ws, append(run, "Do the work.")...)
	log, _ := os.ReadFile(filepath.Join(m.home, ".tupley/logs/hook.log"))
	var id string
	tools := 0
	steps := rewindSteps(t, m, ws)
	for _, s := range steps {
		t.Logf("step %d %s %s %v", s.Step, s.Trigger, s.ToolName, s.ChangedFiles)
		if s.Trigger == "tool" {
			tools++
			id = s.AgentSessionID
		}
	}
	// Two calls of one round make one step.
	if tools != len(script) || steps[len(steps)-1].Trigger != "stop" {
		t.Fatalf("%d tool steps, want %d and one at the end; the tools are %q\n%s\n%s", tools, len(script), mod.tools, out, log)
	}
	done := files(t, ws)
	m.ok(ws, "undo", "--yes")
	if got := read(t, filepath.Join(ws, "one")); !strings.Contains(got, "2") {
		t.Errorf("after undo, one is %q", got)
	}
	m.ok(ws, "rewind", fmt.Sprint(steps[len(steps)-1].Step), "--yes")
	sameTree(t, "back to the end", files(t, ws), done)

	m, ws = computer(), tempDir(t)
	m.ok(ws, "restore", session, "--dir", store)
	sameTree(t, "on another machine", files(t, ws), done)
	opencode(m, ws, "session", "import", filepath.Join(ws, ".tupley/opencode", id+".json"), "--directory", ws)
	opencode(m, ws, append(run, "--session", id, "NO-TOOLS: what did you do?")...)
	if got, want := mod.saw(), []string{"OUT-1", "OUT-2", "OUT-3", "OUT-4", "OUT-5"}; !slices.Equal(got, want) {
		t.Errorf("resumed on another machine, the model was sent %v, want %v", got, want)
	}
}
