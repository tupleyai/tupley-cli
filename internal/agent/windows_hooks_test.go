package agent

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// On Windows a hook is written so that no POSIX shell has to read it. The form is
// the same wherever the test runs.
func TestWindowsHooks(t *testing.T) {
	windowsHooks = true
	t.Cleanup(func() { windowsHooks = false })
	type handler struct {
		Command        string   `json:"command"`
		Args           []string `json:"args"`
		CommandWindows string   `json:"commandWindows"`
	}
	read := func(path, event string) handler {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var f struct {
			Hooks map[string][]struct {
				Hooks []handler `json:"hooks"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(b, &f); err != nil {
			t.Fatal(err)
		}
		if n := tupleyCount(t, string(b), event); n != 1 {
			t.Fatalf("%s: %d tupley handlers, want 1\n%s", event, n, b)
		}
		for _, g := range f.Hooks[event] {
			for _, h := range g.Hooks {
				if h.Command != "" {
					return h
				}
			}
		}
		t.Fatalf("%s: no handler", event)
		return handler{}
	}

	t.Run("claude code starts the program itself", func(t *testing.T) {
		ws, home := setup(t, "w")
		bin := `C:\Users\Jo Smith\AppData\Local\Programs\tupley\tupley.exe`
		if err := (claudeCode{}).InstallHooks(ws, home, bin); err != nil {
			t.Fatal(err)
		}
		tool, stop := read(claudeSettings(ws), "PostToolUse"), read(claudeSettings(ws), "Stop")
		if tool.Command != bin || !slices.Equal(tool.Args, []string{"save", "--hook", "--from", "claude-code"}) || tool.CommandWindows != "" {
			t.Errorf("PostToolUse: %+v", tool)
		}
		if stop.Command != bin || !slices.Equal(stop.Args, []string{"save", "--hook", "--from", "claude-code", "--alert"}) {
			t.Errorf("Stop: %+v", stop)
		}
		before, _ := os.ReadFile(claudeSettings(ws))
		if err := (claudeCode{}).InstallHooks(ws, home, bin); err != nil {
			t.Fatal(err)
		}
		if after, _ := os.ReadFile(claudeSettings(ws)); string(after) != string(before) {
			t.Errorf("a second install changed the file:\n%s", after)
		}
		if err := (claudeCode{}).UninstallHooks(ws, home); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(claudeSettings(ws)); !os.IsNotExist(err) {
			t.Errorf("uninstall left the file: %v", err)
		}
	})

	t.Run("codex gets a PowerShell line", func(t *testing.T) {
		for bin, want := range map[string]string{
			`C:\tools\tupley.exe`:               `C:\tools\tupley.exe save --hook --from codex`,
			`C:\Users\Jo Smith\it's\tupley.exe`: `& 'C:\Users\Jo Smith\it''s\tupley.exe' save --hook --from codex`,
		} {
			ws, home := setup(t, "w")
			if err := (codex{}).InstallHooks(ws, home, bin); err != nil {
				t.Fatal(err)
			}
			tool, stop := read(codexHooks(ws), "PostToolUse"), read(codexHooks(ws), "Stop")
			if tool.Command != want || tool.CommandWindows != want || tool.Args != nil {
				t.Errorf("PostToolUse: %+v, want %q", tool, want)
			}
			if stop.CommandWindows != want+" --alert" {
				t.Errorf("Stop: %+v", stop)
			}
		}
	})

	t.Run("replaces a hook written for a POSIX shell", func(t *testing.T) {
		ws, home := setup(t, "w")
		windowsHooks = false
		if err := (claudeCode{}).InstallHooks(ws, home, "/usr/local/bin/tupley"); err != nil {
			t.Fatal(err)
		}
		windowsHooks = true
		if err := (claudeCode{}).InstallHooks(ws, home, `C:\tools\tupley.exe`); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(claudeSettings(ws))
		if strings.Contains(string(b), "/dev/null") || read(claudeSettings(ws), "Stop").Command != `C:\tools\tupley.exe` {
			t.Errorf("old handler left:\n%s", b)
		}
	})
}
