//go:build !windows

package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// agentProcesses lists the processes whose command line starts a coding agent.
func agentProcesses(ctx context.Context) (out []process) {
	if runtime.GOOS == "linux" {
		dirs, _ := filepath.Glob("/proc/[0-9]*")
		for _, d := range dirs {
			b, err := os.ReadFile(d + "/cmdline")
			if err != nil {
				continue
			}
			line := strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " "))
			if agentName(line) != "" {
				wd, _ := os.Readlink(d + "/cwd")
				out = append(out, process{filepath.Base(d), line, wd})
			}
		}
		return out
	}
	ps, err := exec.CommandContext(ctx, "ps", "-axww", "-o", "pid=,args=").Output()
	if err != nil {
		return nil
	}
	var pids []string
	for _, l := range strings.Split(string(ps), "\n") {
		pid, line, _ := strings.Cut(strings.TrimSpace(l), " ")
		if line = strings.TrimSpace(line); agentName(line) != "" {
			out = append(out, process{pid: pid, line: line})
			pids = append(pids, pid)
		}
	}
	if len(out) == 0 {
		return nil
	}
	// The exit code is 1 if any of the processes is gone.
	lsof, _ := exec.CommandContext(ctx, "lsof", "-a", "-d", "cwd", "-p", strings.Join(pids, ","), "-Fpn").Output()
	dirs, pid := map[string]string{}, ""
	for _, l := range strings.Split(string(lsof), "\n") {
		switch {
		case strings.HasPrefix(l, "p"):
			pid = l[1:]
		case strings.HasPrefix(l, "n"):
			dirs[pid] = l[1:]
		}
	}
	for i := range out {
		out[i].dir = dirs[out[i].pid]
	}
	return out
}
