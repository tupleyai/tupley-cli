package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// If Unchanged missed a change, an edit made before a call would be in no step.
func TestUnchanged(t *testing.T) {
	ctx := context.Background()
	k, err := open(t, t.TempDir(), "p", false)
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	file := func(rel string) string { return filepath.Join(src, filepath.FromSlash(rel)) }
	put := func(rel, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(file(rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file(rel), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(file(rel), at, at)
	}
	for i := range 60 {
		put(fmt.Sprintf("d%d/e/f.txt", i), "data")
	}
	put(".env", "K=v")
	put("node_modules/x.js", "x")
	os.Symlink("d1/e/f.txt", file("link"))
	for _, secrets := range []bool{true, false} {
		check := func(what string, want bool, do, back func()) {
			t.Helper()
			res, err := k.Save(ctx, []Source{{Name: WorkspaceSource, Path: src, IgnoreRules: DefaultIgnores}}, SaveOptions{IncludeSecrets: secrets})
			if err != nil {
				t.Fatal(err)
			}
			do()
			got, err := k.Unchanged(ctx, res.Snapshots[WorkspaceSource], src, DefaultIgnores, secrets)
			if err != nil || got != want {
				t.Errorf("secrets %v, %s: %v, %v", secrets, what, got, err)
			}
			back()
		}
		none := func() {}
		deep := "d37/e/f.txt"
		check("nothing", true, none, none)
		check("an ignored file", true, func() { put("node_modules/x.js", "yy") }, none)
		check("content", false, func() { put(deep, "longer data") }, func() { put(deep, "data") })
		check("time only", false, func() { os.Chtimes(file(deep), time.Now(), time.Now()) }, func() { put(deep, "data") })
		if runtime.GOOS != "windows" { // no executable bit there
			check("mode", false, func() { os.Chmod(file(deep), 0o755) }, func() { os.Chmod(file(deep), 0o644) })
		}
		check("deleted", false, func() { os.Remove(file(deep)) }, func() { put(deep, "data") })
		check("a directory deleted", false, func() { os.RemoveAll(file("d5")) }, func() { put("d5/e/f.txt", "data") })
		check("new", false, func() { put("d9/e/new", "") }, func() { os.Remove(file("d9/e/new")) })
		check("a file became a directory", false, func() { os.Remove(file(deep)); put(deep+"/x", "x") }, func() { os.RemoveAll(file(deep)); put(deep, "data") })
		check("another link target", false, func() { os.Remove(file("link")); os.Symlink("d2/e/f.txt", file("link")) }, func() { os.Remove(file("link")); os.Symlink("d1/e/f.txt", file("link")) })
		check("a secret file", !secrets, func() { put(".env", "K=other") }, func() { put(".env", "K=v") })
	}
}
