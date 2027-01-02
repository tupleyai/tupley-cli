package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// runningAgents returns the coding agents that run in a workspace, as "claude
// (process 123)". It is a precaution, not a guarantee: a desktop app that works on
// several projects from one process is not seen, and neither is an agent on another
// machine. If the process list cannot be read, as on Windows, the answer is "none".
func runningAgents(ctx context.Context, ws string) []string {
	if runtime.GOOS == "windows" {
		return nil // a ps that comes with Git for Windows does not see the agents
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ws = realPath(ws)
	found := map[string]string{} // pid -> program
	args := map[string]string{}
	if runtime.GOOS == "linux" {
		dirs, _ := filepath.Glob("/proc/[0-9]*")
		for _, d := range dirs {
			b, err := os.ReadFile(d + "/cmdline")
			if err != nil {
				continue
			}
			line := strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " "))
			if name := agentProgram(line); name != "" {
				found[filepath.Base(d)], args[filepath.Base(d)] = name, line
			}
		}
	} else {
		out, err := exec.CommandContext(ctx, "ps", "-axww", "-o", "pid=,args=").Output()
		if err != nil {
			return nil
		}
		for _, l := range strings.Split(string(out), "\n") {
			pid, line, _ := strings.Cut(strings.TrimSpace(l), " ")
			if name := agentProgram(strings.TrimSpace(line)); name != "" {
				found[pid], args[pid] = name, line
			}
		}
	}
	delete(found, strconv.Itoa(os.Getpid()))
	if len(found) == 0 {
		return nil
	}
	pids := sortedKeys(found)
	dirs := workingDirs(ctx, pids)
	var out []string
	for _, pid := range pids {
		in := dirs[pid] != "" && within(realPath(dirs[pid]), ws)
		for _, flag := range []string{" -C ", " --cd ", " --cd="} {
			if _, rest, ok := strings.Cut(args[pid], flag); ok && found[pid] == "codex" {
				in = in || rest == ws || strings.HasPrefix(rest, ws+" ")
			}
		}
		if in {
			out = append(out, fmt.Sprintf("%s (process %s)", found[pid], pid))
		}
	}
	return out
}

var agentPackage = regexp.MustCompile(`/(claude)/versions/|/@anthropic-ai/(claude)-code|/@openai/(codex)/`)

// agentProgram returns "claude" or "codex" if a command line starts one.
func agentProgram(line string) string {
	// The path may have spaces, so look at every place where it could end.
	program := line
	if i := strings.Index(line, " -"); i >= 0 {
		program = line[:i]
	}
	first, rest, _ := strings.Cut(program, " ")
	for _, p := range []string{first, program} {
		if b := filepath.Base(p); b == "claude" || b == "codex" {
			return b
		}
	}
	// Started by path, or as a script by node.
	script, _, _ := strings.Cut(rest, " ")
	if b := filepath.Base(first); b != "node" && b != "bun" {
		script = first
	} else if b := filepath.Base(script); b == "claude" || b == "codex" {
		return b
	}
	for _, m := range agentPackage.FindStringSubmatch(script) {
		if m == "claude" || m == "codex" {
			return m
		}
	}
	return ""
}

func workingDirs(ctx context.Context, pids []string) map[string]string {
	out := map[string]string{}
	if runtime.GOOS == "linux" {
		for _, pid := range pids {
			out[pid], _ = os.Readlink("/proc/" + pid + "/cwd")
		}
		return out
	}
	// The exit code is 1 if any of the processes is gone.
	b, _ := exec.CommandContext(ctx, "lsof", "-a", "-d", "cwd", "-p", strings.Join(pids, ","), "-Fpn").Output()
	pid := ""
	for _, l := range strings.Split(string(b), "\n") {
		switch {
		case strings.HasPrefix(l, "p"):
			pid = l[1:]
		case strings.HasPrefix(l, "n"):
			out[pid] = l[1:]
		}
	}
	return out
}

func within(p, dir string) bool {
	sep := string(filepath.Separator)
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, sep)+sep)
}
