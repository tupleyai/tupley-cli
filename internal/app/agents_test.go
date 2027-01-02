package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/engine"
)

// fakeAgent keeps its sessions in <home>/.fake/<workspace base name>.
type fakeAgent struct{ installed *[]string }

func (fakeAgent) Name() string { return "fake" }
func (fakeAgent) Detect(_, home string) bool {
	_, err := os.Stat(filepath.Join(home, ".fake"))
	return err == nil
}
func (fakeAgent) dir(ws, home string) string { return filepath.Join(home, ".fake", filepath.Base(ws)) }
func (f fakeAgent) StatePaths(ws, home string) []StatePath {
	return []StatePath{
		{Name: "fake-Sessions", Path: f.dir(ws, home)},
		{Name: "fake-inside", Path: filepath.Join(ws, ".tupley/fake"), Optional: true},
		{Name: "fake-missing", Path: filepath.Join(home, ".fake/none"), Optional: true},
	}
}
func (f fakeAgent) RestoreTargets(saved []StatePath, ws, home string) (map[string]string, error) {
	out := map[string]string{}
	for _, s := range saved {
		switch s.Name {
		case "fake-Sessions":
			out[s.Name] = f.dir(ws, home)
		case "fake-inside":
			out[s.Name] = filepath.Join(ws, ".tupley/fake")
		default:
			return nil, errors.New("unknown state " + s.Name)
		}
	}
	return out, nil
}
func (fakeAgent) HookFile(ws string) string    { return filepath.Join(ws, ".fake-hooks") }
func (fakeAgent) ExcludeFile(name string) bool { return name == "auth.json" }
func (f fakeAgent) InstallHooks(ws, _, bin string) (string, error) {
	*f.installed = append(*f.installed, ws+" "+bin)
	return "trust me", nil
}
func (fakeAgent) UninstallHooks(_, _ string) error { return nil }
func (fakeAgent) ParseHook(b []byte) (HookEvent, error) {
	var in struct{ Kind, SID, Cwd string }
	if err := json.Unmarshal(b, &in); err != nil {
		return HookEvent{}, err
	}
	if in.Kind == "noise" {
		return HookEvent{}, ErrIgnoreEvent
	}
	return HookEvent{Trigger: "tool", ToolName: in.Kind, AgentSessionID: in.SID, Cwd: in.Cwd}, nil
}
func (fakeAgent) ResumeCommand(id string) []string {
	if id == "" {
		return nil
	}
	return []string{"fake", "--resume", id}
}

func put(t *testing.T, p, data string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(data), 0o600)); err != nil {
		t.Fatal(err)
	}
}

func get(p string) string { b, _ := os.ReadFile(p); return string(b) }

func TestAgentSeam(t *testing.T) {
	t.Setenv("TUPLEY_PASSPHRASE", "p")
	for _, k := range []string{"TUPLEY_ROOT", "TUPLEY_SESSION", "TUPLEY_TOKEN"} {
		t.Setenv(k, "")
	}
	ctx := context.Background()
	var installed []string
	newApp := func() *App {
		return &App{Home: t.TempDir(), Agents: []AgentAdapter{fakeAgent{&installed}}, Warn: t.Logf}
	}
	a := newApp()
	ws, store := filepath.Join(t.TempDir(), "one"), t.TempDir()
	put(t, filepath.Join(ws, "code"), "c")
	put(t, filepath.Join(ws, ".tupley/fake/export.json"), "exported")
	put(t, filepath.Join(a.Home, ".fake/one/s.jsonl"), "talk")
	put(t, filepath.Join(a.Home, ".fake/one/auth.json"), "credential")

	in, err := a.Init(ctx, InitOptions{Workspace: ws, Root: config.Root{Root: engine.FileURL(store)}, TupleyBin: "/bin/tupley"})
	if err != nil {
		t.Fatal(err)
	}
	if in.Agent != "fake" || !in.Hooks || in.HookNotice != "trust me" || !reflect.DeepEqual(installed, []string{ws + " /bin/tupley"}) {
		t.Fatalf("init: %+v, installed %v", in, installed)
	}

	if _, _, err := a.HookRequest(ws, false, []byte(`{"kind":"noise"}`), Request{}); !errors.Is(err, ErrIgnoreEvent) {
		t.Fatalf("noise: %v", err)
	}
	_, req, err := a.HookRequest(ws, false, []byte(`{"kind":"Bash","sid":"s-1"}`), Request{})
	if err != nil {
		t.Fatal(err)
	}
	step, err := a.Save(ctx, ws, req)
	if err != nil {
		t.Fatal(err)
	}
	if step.ToolName != "Bash" || step.AgentSessionID != "s-1" || step.Agent != "fake" || len(step.StatePaths) != 2 || len(step.Snapshots) != 2 {
		t.Fatalf("step: %+v", step)
	}
	// A manual save keeps the conversation it belongs to.
	if step, err = a.Save(ctx, ws, Request{Trigger: "manual"}); err != nil || step.AgentSessionID != "s-1" {
		t.Fatalf("manual step: %+v %v", step, err)
	}

	// Another machine, another path; other sessions there must survive.
	b := newApp()
	ws2 := filepath.Join(t.TempDir(), "two")
	put(t, filepath.Join(b.Home, ".fake/two/other.jsonl"), "other talk")
	r, err := b.Restore(ctx, RestoreOptions{Session: in.Session, Workspace: ws2, Root: config.Root{Root: engine.FileURL(store)}, TupleyBin: "/usr/bin/tupley"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.ResumeCommand, []string{"fake", "--resume", "s-1"}) || !r.Hooks || installed[len(installed)-1] != ws2+" /usr/bin/tupley" {
		t.Errorf("restore: %+v, installed %v", r, installed)
	}
	for p, want := range map[string]string{
		filepath.Join(ws2, "code"):                     "c",
		filepath.Join(ws2, ".tupley/fake/export.json"): "exported",
		filepath.Join(b.Home, ".fake/two/s.jsonl"):     "talk",
		filepath.Join(b.Home, ".fake/two/other.jsonl"): "other talk",
		filepath.Join(b.Home, ".fake/two/auth.json"):   "",
	} {
		if got := get(p); got != want {
			t.Errorf("%s holds %q, want %q", p, got, want)
		}
	}
	if s, err := b.Save(ctx, ws2, Request{Trigger: "manual"}); err != nil || s.Step != 4 {
		t.Errorf("save after restore: %+v %v", s, err)
	}

	// --no-hooks
	ws3 := t.TempDir()
	n := len(installed)
	in, err = a.Init(ctx, InitOptions{Workspace: ws3, Root: config.Root{Root: engine.FileURL(store)}, Agent: "fake", NoHooks: true})
	if err != nil || in.Hooks || len(installed) != n {
		t.Errorf("--no-hooks: %+v %v", in, err)
	}
}

func TestParseStatePaths(t *testing.T) {
	root := "/"
	if runtime.GOOS == "windows" {
		root = `C:\`
	}
	got, err := ParseStatePaths([]string{"a=" + root + "x/../y", "B.c-1=" + root + "z=1"})
	if err != nil || !reflect.DeepEqual(got, map[string]string{"a": root + "y", "B.c-1": root + "z=1"}) {
		t.Errorf("%v %v", got, err)
	}
	for _, bad := range []string{"a", "a=rel", "../x=" + root + "y", "=" + root + "y", "a/b=" + root + "y"} {
		if _, err := ParseStatePaths([]string{bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestShellQuote(t *testing.T) {
	if got := shellQuote([]string{"sh", "-c", `echo "$1" 'x'`, "", "a/b=c"}, false); got != `sh -c 'echo "$1" '\''x'\''' '' a/b=c` {
		t.Error(got)
	}
	// For Windows, the same wherever the test runs.
	if got := shellQuote([]string{"tupley", `C:\it's here`, "", `$a 'x' b`, "a/b=c"}, true); got != `tupley "C:\it's here" "" '$a ''x'' b' a/b=c` {
		t.Error(got)
	}
}

func TestOverlaps(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"/a", "/a", true}, {"/a", "/a/b", true}, {"/a/b", "/a", true}, {"/a", "/ab", false}, {"/a", "/..b", false}} {
		if got := overlaps(c.a, c.b); got != c.want {
			t.Errorf("overlaps(%s, %s) = %v", c.a, c.b, got)
		}
	}
}
