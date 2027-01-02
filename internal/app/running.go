package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// process is a program that runs now.
type process struct {
	pid  string
	line string // the command line
	dir  string // the working directory; "" if it cannot be read
}

// runningAgents returns the coding agents that run in a workspace, as "claude
// (process 123)". It is a precaution, not a guarantee: a desktop app that works on
// several projects from one process is not seen, and neither is an agent on another
// machine. What cannot be read of the process list counts as not running.
func runningAgents(ctx context.Context, ws string) []string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ws = realPath(ws)
	found := agentProcesses(ctx)
	slices.SortFunc(found, func(a, b process) int { return strings.Compare(a.pid, b.pid) })
	var out []string
	for _, p := range found {
		name := agentName(p.line)
		if p.pid == strconv.Itoa(os.Getpid()) {
			continue
		}
		if p.dir != "" && within(realPath(p.dir), ws) || name == "codex" && codexIn(p, ws) {
			out = append(out, fmt.Sprintf("%s (process %s)", name, p.pid))
		}
	}
	return out
}

// agentName returns "claude" or "codex" if a command line of this system starts one.
func agentName(line string) string {
	if runtime.GOOS == "windows" {
		return agentProgramWindows(line)
	}
	return agentProgram(line)
}

// codexIn reports whether a flag of Codex names the workspace.
func codexIn(p process, ws string) bool {
	if runtime.GOOS == "windows" {
		dir := codexDir(splitWindows(p.line))
		if dir != "" && !filepath.IsAbs(dir) {
			if p.dir == "" {
				return false
			}
			dir = filepath.Join(p.dir, dir)
		}
		return dir != "" && within(realPath(dir), ws)
	}
	for _, flag := range []string{" -C ", " --cd ", " --cd="} {
		if _, rest, ok := strings.Cut(p.line, flag); ok && (rest == ws || strings.HasPrefix(rest, ws+" ")) {
			return true
		}
	}
	return false
}

func codexDir(argv []string) string {
	for i, a := range argv {
		if dir, ok := strings.CutPrefix(a, "--cd="); ok {
			return dir
		}
		if (a == "-C" || a == "--cd") && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

var agentPackage = regexp.MustCompile(`/(claude)/versions/|/@anthropic-ai/(claude)-code|/@openai/(codex)/`)

func packageAgent(script string) string {
	for _, m := range agentPackage.FindStringSubmatch(script) {
		if m == "claude" || m == "codex" {
			return m
		}
	}
	return ""
}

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
	return packageAgent(script)
}

// agentProgramWindows is agentProgram for a command line of Windows, which has quotes
// around a path with spaces, if whoever started the program was careful.
func agentProgramWindows(line string) string {
	argv := splitWindows(line)
	if len(argv) == 0 {
		return ""
	}
	if !strings.HasPrefix(line, `"`) && strings.Contains(argv[0], `\`) && !strings.HasSuffix(strings.ToLower(argv[0]), ".exe") {
		if i := strings.Index(strings.ToLower(line)+" ", ".exe "); i >= 0 {
			argv = append([]string{line[:i+4]}, splitWindows(line[i+4:])...)
		}
	}
	normal := func(p string) (full, base string) {
		full = strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
		base = full[strings.LastIndex(full, "/")+1:]
		for _, ext := range []string{".exe", ".cmd"} {
			base = strings.TrimSuffix(base, ext)
		}
		return full, base
	}
	script, base := normal(argv[0])
	if base == "node" || base == "bun" {
		script, base = "", ""
		for _, a := range argv[1:] {
			if !strings.HasPrefix(a, "-") {
				script, base = normal(a)
				break
			}
		}
	}
	if base == "claude" || base == "codex" {
		return base
	}
	return packageAgent(script)
}

// splitWindows takes a command line apart by the rules of the C runtime: quotes group,
// and only before a quote a backslash means anything but itself.
func splitWindows(line string) (argv []string) {
	var arg strings.Builder
	in, quoted := false, false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '\\':
			n := 1
			for i+n < len(line) && line[i+n] == '\\' {
				n++
			}
			in = true
			// The program itself cannot have a quote in it, so there none is escaped.
			if i+n < len(line) && line[i+n] == '"' && len(argv) > 0 {
				arg.WriteString(strings.Repeat(`\`, n/2))
				if n%2 == 1 {
					arg.WriteByte('"')
					n++
				}
			} else {
				arg.WriteString(line[i : i+n])
			}
			i += n - 1
		case c == '"':
			in, quoted = true, !quoted
		case (c == ' ' || c == '\t') && !quoted:
			if in {
				argv = append(argv, arg.String())
				arg.Reset()
				in = false
			}
		default:
			in = true
			arg.WriteByte(c)
		}
	}
	if in {
		argv = append(argv, arg.String())
	}
	return argv
}

// within compares two real paths.
func within(p, dir string) bool {
	if runtime.GOOS == "windows" {
		p, dir = strings.ToLower(p), strings.ToLower(dir)
	}
	sep := string(filepath.Separator)
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, sep)+sep)
}
