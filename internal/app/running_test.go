package app

import (
	"slices"
	"testing"
)

func TestAgentProgram(t *testing.T) {
	for line, want := range map[string]string{
		"claude":                                                "claude",
		"/Users/me/.local/bin/claude -c":                        "claude",
		"/opt/my tools/codex --cd /w":                           "codex",
		"node /usr/local/bin/claude":                            "claude",
		"/home/me/.local/share/claude/versions/2.1.0":           "claude",
		"node /usr/lib/node_modules/@openai/codex/bin/codex.js": "codex",
		"node server.js":                                        "",
		"vim claude":                                            "",
		"/usr/bin/ssh host":                                     "",
	} {
		if got := agentProgram(line); got != want {
			t.Errorf("%s: %q, want %q", line, got, want)
		}
	}
}

func TestAgentProgramWindows(t *testing.T) {
	for line, want := range map[string]string{
		`claude`:     "claude",
		`claude.exe`: "claude",
		`"C:\Users\Jo Smith\.local\bin\claude.exe" --resume x`:                                              "claude",
		`C:\Users\Jo Smith\.local\bin\claude.exe --resume x`:                                                "claude",
		`C:\Users\me\.local\bin\Claude.EXE`:                                                                 "claude",
		`"C:\Users\me\AppData\Local\claude\versions\2.1.0\claude.exe"`:                                      "claude",
		`C:\Users\me\.local\share\claude\versions\2.1.0 -c`:                                                 "claude",
		`C:\npm\claude.cmd -p hi`:                                                                           "claude",
		`"C:\Program Files\nodejs\node.exe"  "C:\npm\node_modules\@anthropic-ai\claude-code\cli.js" -p hi`:  "claude",
		`C:\Program Files\nodejs\node.exe C:\npm\node_modules\@anthropic-ai\claude-code\cli.js`:             "claude",
		`node --no-warnings=x "C:\my npm\node_modules\@openai\codex\bin\codex.js" -C .`:                     "codex",
		`"C:\npm\node_modules\@openai\codex\vendor\x86_64-pc-windows-msvc\codex\codex.exe" exec "say \"hi"`: "codex",
		`bun.exe C:/tools/claude`:                                                                           "claude",
		`"C:\Program Files\nodejs\node.exe" server.js C:\x\claude.exe`:                                      "",
		`node server.js --name claude`:                                                                      "",
		`node`:                                                                                              "",
		`"C:\claude\other.exe"`:                                                                             "",
		`C:\tools\claude-helper.exe`:                                                                        "",
		``:                                                                                                  "",
	} {
		if got := agentProgramWindows(line); got != want {
			t.Errorf("%s: %q, want %q", line, got, want)
		}
	}
}

func TestSplitWindows(t *testing.T) {
	for line, want := range map[string][]string{
		`a b  c`:                          {"a", "b", "c"},
		`"C:\my dir\a.exe" -C "D:\w x\\"`: {`C:\my dir\a.exe`, "-C", `D:\w x\`},
		`"C:\dir\" x`:                     {`C:\dir\`, "x"},
		`a "say \"hi\"" \\srv\x ""`:       {"a", `say "hi"`, `\\srv\x`, ""},
	} {
		if got := splitWindows(line); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", line, got, want)
		}
	}
	for line, want := range map[string]string{
		`codex -C "C:\my ws" x`: `C:\my ws`, `codex --cd=D:\w`: `D:\w`, `codex exec --cd .`: ".", `codex -C`: "", `codex`: "",
	} {
		if got := codexDir(splitWindows(line)); got != want {
			t.Errorf("%s: %q, want %q", line, got, want)
		}
	}
}
