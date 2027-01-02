package workspace

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func touch(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFind(t *testing.T) {
	home := t.TempDir()
	touch(t, home+"/.tupley/config.json") // global config, not a workspace
	touch(t, home+"/repo/.git/HEAD")
	touch(t, home+"/repo/pkg/.tupley/config.json")
	touch(t, home+"/repo/pkg/src/x")
	touch(t, home+"/plain/x")
	for from, want := range map[string]string{
		"/repo/pkg/src": "/repo/pkg", "/repo": "/repo", "/repo/.git": "/repo", "/plain": "/plain",
	} {
		if got := Find(filepath.Join(home, from), home); got != filepath.Join(home, want) {
			t.Errorf("Find(%s) = %s", from, got)
		}
	}
	if runtime.GOOS == "windows" { // the same directory in any case
		if got := Find(filepath.Join(home, "plain"), strings.ToUpper(home)); got != filepath.Join(home, "plain") {
			t.Errorf("the global config was taken for a workspace: %s", got)
		}
	}
}

func TestInstallCommands(t *testing.T) {
	d := t.TempDir()
	for _, f := range []string{"package-lock.json", "pnpm-lock.yaml", "uv.lock", "requirements.txt"} {
		touch(t, filepath.Join(d, f))
	}
	if got := fmt.Sprint(InstallCommands(d)); got != "[[pnpm install --frozen-lockfile] [uv sync]]" {
		t.Error(got)
	}
	if got := Lockfiles(d); len(got) != 4 {
		t.Error(got)
	}
}

func TestGitInfo(t *testing.T) {
	d := t.TempDir()
	if GitInfo(context.Background(), d) != nil {
		t.Error("git info outside a repository")
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", d, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q", "-b", "work")
	if g := GitInfo(context.Background(), d); g == nil || g.Head != "" || g.Branch != "work" || g.Dirty {
		t.Errorf("before the first commit: %+v", g)
	}
	git("commit", "-q", "--allow-empty", "-m", "x")
	touch(t, d+"/new")
	if g := GitInfo(context.Background(), d); g == nil || len(g.Head) != 40 || !g.Dirty {
		t.Errorf("%+v", g)
	}
}
