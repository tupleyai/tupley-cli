package agent

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// openCode supports OpenCode 2.x. Its sessions live in one SQLite database for
// all projects, and that database also holds provider keys and account tokens,
// so it is never captured. Instead a small project plugin exports the session
// as JSON into the workspace before each save, and resume imports it.
type openCode struct{}

const openCodeSessions = "opencode-sessions"

//go:embed opencode_plugin.js
var openCodePlugin string

const openCodePluginMark = "// Installed by tupley. Remove with: tupley hooks uninstall --agent opencode"

func (openCode) Name() string { return "opencode" }

func openCodeExports(workspace string) string {
	return filepath.Join(workspace, ".tupley", "opencode")
}

func openCodePluginPath(workspace string) string {
	return filepath.Join(workspace, ".opencode", "plugins", "tupley.js")
}

func (openCode) usedHere(workspace, home string) bool {
	if isDir(filepath.Join(workspace, ".opencode")) || isDir(openCodeExports(workspace)) {
		return true
	}
	for _, n := range []string{"opencode.json", "opencode.jsonc"} {
		if _, err := os.Stat(filepath.Join(workspace, n)); err == nil {
			return true
		}
	}
	return false
}

func (o openCode) Detect(workspace, home string) bool {
	return o.usedHere(workspace, home) ||
		isDir(filepath.Join(envDir("XDG_DATA_HOME", filepath.Join(home, ".local", "share")), "opencode")) ||
		isDir(filepath.Join(envDir("XDG_CONFIG_HOME", filepath.Join(home, ".config")), "opencode"))
}

func (openCode) StatePaths(workspace, home string) []StatePath {
	return []StatePath{{openCodeSessions, openCodeExports(realPath(workspace)), true}}
}

func (openCode) RestoreTargets(saved []StatePath, workspace, home string) map[string]string {
	out := map[string]string{}
	for _, s := range saved {
		if s.Name == openCodeSessions {
			out[s.Name] = openCodeExports(realPath(workspace))
		}
	}
	return out
}

func (openCode) InstallHooks(workspace, home, tupleyBin string) error {
	if _, err := hookCommand("opencode", tupleyBin); err != nil {
		return err
	}
	path := openCodePluginPath(workspace)
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil && !strings.HasPrefix(string(old), openCodePluginMark) {
		return fmt.Errorf("%s exists and was not written by tupley; move it away and try again", path)
	}
	// Exports are conversations: keep them out of git.
	ignore := filepath.Join(openCodeExports(workspace), ".gitignore")
	if _, err := os.Stat(ignore); errors.Is(err, fs.ErrNotExist) {
		if err := writeAtomic(ignore, []byte("*\n")); err != nil {
			return err
		}
	}
	body := openCodePluginMark + "\n" + strings.Replace(openCodePlugin, `"__TUPLEY_BIN__"`, string(encode(tupleyBin)), 1)
	if body == string(old) {
		return nil
	}
	return writeAtomic(path, []byte(body))
}

func (openCode) UninstallHooks(workspace, home string) error {
	path := openCodePluginPath(workspace)
	old, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !strings.HasPrefix(string(old), openCodePluginMark) {
		return nil // not ours
	}
	return os.Remove(path)
}

// ParseHook reads the payload our own plugin sends; OpenCode has no command
// hooks. export_error is set when the session could not be exported: saving
// then would pair new files with an old conversation, so it is an error.
func (openCode) ParseHook(stdin []byte) (HookEvent, error) {
	var p struct {
		ExportError string `json:"export_error"`
	}
	if json.Unmarshal(stdin, &p) == nil && p.ExportError != "" {
		return HookEvent{}, fmt.Errorf("opencode session export failed: %s", p.ExportError)
	}
	return parseCommandHook("opencode", stdin, map[string]string{"tool": TriggerTool, "stop": TriggerStop})
}

// The import must succeed first: "opencode --session" silently starts an empty
// session when the ID is unknown. Importing an existing session is a no-op.
const openCodeResume = `f=".tupley/opencode/$1.json"
[ -f "$f" ] || { echo "tupley: $f not found; run this from the root of the restored workspace" >&2; exit 1; }
opencode session import "$f" --directory "$PWD" && exec opencode --session "$1"`

// The same for Windows. It has no double quotes, because Windows PowerShell drops them
// when it passes the line on.
const openCodeResumeWindows = `& { param($id) $f = '.tupley/opencode/' + $id + '.json'; ` +
	`if (-not (Test-Path -LiteralPath $f)) { Write-Output ('tupley: ' + $f + ' not found; run this from the root of the restored workspace'); exit 1 }; ` +
	`opencode session import $f --directory $PWD.Path; if ($LASTEXITCODE -eq 0) { opencode --session $id }; exit $LASTEXITCODE }`

func (openCode) ResumeCommand(id string) []string {
	if !validSessionID(id) {
		return nil
	}
	if runtime.GOOS == "windows" {
		// PowerShell appends what follows the command to it, so the ID is its argument.
		return []string{"powershell", "-NoProfile", "-Command", openCodeResumeWindows, id}
	}
	return []string{"sh", "-c", openCodeResume, "tupley-resume", id}
}
