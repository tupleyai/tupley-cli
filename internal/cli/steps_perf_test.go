//go:build !windows

package cli_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tupleyai/tupley-cli/internal/s3test"
)

// TestStepsPerf measures review, history and recover on long histories. It takes a
// quarter of an hour for 5000 steps, so it only runs when asked:
//
//	TUPLEY_TEST_STEPS=50,500,5000 go test ./internal/cli -run StepsPerf -v -timeout 2h
//
// With TUPLEY_TEST_STEPS_S3=1 the steps are in a fake S3 server on this machine,
// which counts the requests; its times are not those of a real network.
func TestStepsPerf(t *testing.T) {
	sizes := os.Getenv("TUPLEY_TEST_STEPS")
	if sizes == "" {
		t.Skip("set TUPLEY_TEST_STEPS=50,500,5000")
	}
	env, flags := noAgentEnv, []string{}
	var srv *s3test.Server
	if os.Getenv("TUPLEY_TEST_STEPS_S3") != "" {
		srv = s3test.New("team/x/")
		defer srv.Close()
		b := fakeS3(srv)
		env, flags = append(append(slices.Clone(env), b.env...), pass), append(b.flags, "--include-secrets")
	}
	m, ws := newMachine(t, env...), tempDir(t)
	name := func(i int) string { return fmt.Sprintf("src/%02d/f%03d.ts", i%20, i%400) }
	for i := range 400 {
		write(t, filepath.Join(ws, name(i)), strings.Repeat(fmt.Sprintln("line", i), 100), 0o644)
	}
	write(t, filepath.Join(ws, ".env"), "A=1", 0o600)
	m.init(ws, flags...)
	m.ok(ws, "save") // step 1 has .env, step 2 does not
	os.Remove(filepath.Join(ws, ".env"))
	t.Logf("%s/%s, %d CPUs, fake S3: %v", runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), srv != nil)

	measure := func(what string, args ...string) {
		t.Helper()
		if srv != nil {
			srv.TakeLog()
		}
		cmd := exec.Command(binary, args...)
		cmd.Dir, cmd.Env = ws, append([]string{"HOME=" + m.home, "PATH=" + systemPath}, m.env...)
		start := time.Now()
		out, err := cmd.CombinedOutput()
		took := time.Since(start)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		rss := cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss
		if runtime.GOOS == "linux" {
			rss *= 1024
		}
		reads := ""
		if srv != nil {
			n := map[string]int{}
			for _, l := range srv.TakeLog() {
				verb, _, _ := strings.Cut(l, " ")
				n[verb]++
			}
			reads = fmt.Sprintf("  %d GET, %d LIST", n["GET"], n["LIST"])
		}
		t.Logf("  %-34s %6d ms  %4d MB%s", what, took.Milliseconds(), rss>>20, reads)
	}
	step := 1
	for _, s := range strings.Split(sizes, ",") {
		want, err := strconv.Atoi(s)
		if err != nil {
			t.Fatal(err)
		}
		var saves []time.Duration
		for ; step < want; step++ {
			write(t, filepath.Join(ws, name(step*7)), fmt.Sprint(step, strings.Repeat(" word", 200)), 0o644)
			write(t, filepath.Join(ws, name(step*13)), fmt.Sprint(step, strings.Repeat(" text", 200)), 0o644)
			if step%10 == 0 {
				os.Remove(filepath.Join(ws, name(step*3)))
			}
			start := time.Now()
			m.ok(ws, "save", "--trigger", "tool", "--tool", "Bash")
			saves = append(saves, time.Since(start))
		}
		recent := slices.Clone(saves[max(0, len(saves)-40):])
		slices.Sort(recent)
		t.Logf("%d steps; median of the last %d saves %d ms", step, len(recent), recent[len(recent)/2].Milliseconds())
		cold := func() { os.RemoveAll(filepath.Join(m.home, ".tupley/cache")) }
		for _, c := range []struct {
			what string
			args []string
		}{
			{"review --last 50", []string{"review", "--last", "50"}},
			{"review --last 0 (all steps)", []string{"review", "--last", "0"}},
			{"history --path .env", []string{"history", "--path", ".env"}},
			{"recover .env --from 1", []string{"recover", ".env", "--from", "1"}},
			{"recover .env (finds the step)", []string{"recover", ".env"}},
		} {
			measure(c.what, c.args...)
			cold()
			measure(c.what+", no cache", c.args...)
		}
	}
}
