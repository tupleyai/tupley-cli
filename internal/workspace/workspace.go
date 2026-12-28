// Package workspace collects facts about a workspace and its host.
package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

// Find returns the workspace for a directory: the nearest parent with a Tupley
// config, else the git root, else the directory itself. The home directory is
// skipped in the first search because ~/.tupley is the global configuration.
func Find(dir, home string) string {
	for d := dir; ; d = filepath.Dir(d) {
		if d != home && exists(filepath.Join(config.Dir(d), "config.json")) {
			return d
		}
		if d == filepath.Dir(d) {
			break
		}
	}
	for d := dir; ; d = filepath.Dir(d) {
		if exists(filepath.Join(d, ".git")) {
			return d
		}
		if d == filepath.Dir(d) {
			return dir
		}
	}
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// GitInfo describes the repository at dir, or nil if there is none or git is
// not installed.
func GitInfo(ctx context.Context, dir string) *meta.Git {
	if !exists(filepath.Join(dir, ".git")) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		// Do not take the index lock: the agent may be running git right now.
		cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	status, err := git("status", "--porcelain")
	if err != nil {
		return nil
	}
	g := &meta.Git{Dirty: status != ""}
	g.Head, _ = git("rev-parse", "--verify", "--quiet", "HEAD") // empty before the first commit
	g.Branch, _ = git("symbolic-ref", "--short", "--quiet", "HEAD")
	return g
}

// Host describes this machine.
func Host() meta.Host {
	h, _ := os.Hostname()
	return meta.Host{Hostname: h, Provider: provider()}
}

func provider() string {
	switch {
	case os.Getenv("E2B_SANDBOX") != "" || os.Getenv("E2B_SANDBOX_ID") != "":
		return "e2b"
	case os.Getenv("DAYTONA_SANDBOX_ID") != "":
		return "daytona"
	case os.Getenv("MODAL_SANDBOX_ID") != "" || os.Getenv("MODAL_TASK_ID") != "":
		return "modal"
	case exists("/.dockerenv"):
		return "docker"
	}
	return "unknown"
}

// installs lists lockfiles with their install command. Within a group only the
// first match counts.
var installs = [][]struct {
	file string
	cmd  []string
}{
	{
		{"pnpm-lock.yaml", []string{"pnpm", "install", "--frozen-lockfile"}},
		{"yarn.lock", []string{"yarn", "install", "--immutable"}},
		{"bun.lock", []string{"bun", "install", "--frozen-lockfile"}},
		{"bun.lockb", []string{"bun", "install", "--frozen-lockfile"}},
		{"package-lock.json", []string{"npm", "ci"}},
	},
	{
		{"uv.lock", []string{"uv", "sync"}},
		{"poetry.lock", []string{"poetry", "install"}},
		{"requirements.txt", []string{"pip", "install", "-r", "requirements.txt"}},
	},
}

// InstallCommands returns the dependency install commands for a workspace.
func InstallCommands(dir string) [][]string {
	var out [][]string
	for _, group := range installs {
		for _, l := range group {
			if exists(filepath.Join(dir, l.file)) {
				out = append(out, l.cmd)
				break
			}
		}
	}
	return out
}

// Lockfiles returns "sha256:..." for each lockfile in the workspace root.
func Lockfiles(dir string) map[string]string {
	out := map[string]string{}
	for _, group := range installs {
		for _, l := range group {
			if f, err := os.Open(filepath.Join(dir, l.file)); err == nil {
				h := sha256.New()
				if _, err := io.Copy(h, f); err == nil {
					out[l.file] = "sha256:" + hex.EncodeToString(h.Sum(nil))
				}
				f.Close()
			}
		}
	}
	return out
}
