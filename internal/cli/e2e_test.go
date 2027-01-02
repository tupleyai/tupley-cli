package cli_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/flock"
	"github.com/tupleyai/tupley-cli/internal/meta"
	"github.com/tupleyai/tupley-cli/internal/s3test"
)

// The tests run the real binary, one process per command, as an agent would.
var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tupley-e2e")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "tupley")
	if runtime.GOOS == "windows" {
		binary += ".exe"
		systemPath = os.Getenv("PATH") // the runner has no coding agent installed
	}
	if out, err := exec.Command("go", "build", "-o", binary, "../../cmd/tupley").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// systemPath has git and ps, but not the coding agents that may be installed on
// the machine that runs the tests.
var systemPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// homeEnv makes dir the home directory of a process.
func homeEnv(dir string) []string { return []string{"HOME=" + dir, "USERPROFILE=" + dir} }

// machine is a computer with its own home directory.
type machine struct {
	t    *testing.T
	home string
	env  []string
}

func newMachine(t *testing.T, env ...string) *machine {
	return &machine{t, tempDir(t), env}
}

// tempDir is t.TempDir with symlinks resolved (/var on macOS).
func tempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

type result struct {
	out, err string
	code     int
}

func (m *machine) exec(dir, stdin string, args ...string) result {
	m.t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Dir = dir
	for _, kv := range os.Environ() {
		if k := strings.ToUpper(kv); !strings.HasPrefix(k, "TUPLEY_") && !strings.HasPrefix(k, "HOME=") && !strings.HasPrefix(k, "USERPROFILE=") && !strings.HasPrefix(k, "PATH=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(append(append(cmd.Env, homeEnv(m.home)...), "PATH="+systemPath), m.env...)
	cmd.Stdin = strings.NewReader(stdin)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	if err != nil && cmd.ProcessState == nil {
		m.t.Fatal(err)
	}
	return result{o.String(), e.String(), cmd.ProcessState.ExitCode()}
}

func (m *machine) ok(dir string, args ...string) string {
	m.t.Helper()
	r := m.exec(dir, "", args...)
	if r.code != 0 {
		m.t.Fatalf("tupley %v: exit %d\n%s%s", args, r.code, r.out, r.err)
	}
	return r.out
}

func (m *machine) fails(want, dir string, args ...string) {
	m.t.Helper()
	r := m.exec(dir, "", args...)
	if r.code == 0 || !strings.Contains(r.err, want) {
		m.t.Fatalf("tupley %v: exit %d, want an error with %q\n%s%s", args, r.code, want, r.out, r.err)
	}
}

func (m *machine) json(v any, dir string, args ...string) {
	m.t.Helper()
	out := m.ok(dir, append(args, "--json")...)
	if err := json.Unmarshal([]byte(out), v); err != nil {
		m.t.Fatalf("tupley %v: %v in %s", args, err, out)
	}
}

func (m *machine) save(dir string, args ...string) meta.Step {
	m.t.Helper()
	var s meta.Step
	m.json(&s, dir, append([]string{"save"}, args...)...)
	return s
}

func (m *machine) init(dir string, args ...string) string {
	m.t.Helper()
	var r struct{ Session string }
	m.json(&r, dir, append([]string{"init"}, args...)...)
	return r.Session
}

func write(t *testing.T, path, data string, mode fs.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	os.Remove(path)
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// tree describes every entry below dir, by its path with slashes: type, mode, mtime
// and content.
func tree(t *testing.T, dir string, skip ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		for _, s := range skip {
			if rel == s {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		st, err := os.Lstat(p)
		if err != nil {
			return err
		}
		desc := st.Mode().String()
		switch {
		case st.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			desc = "link " + filepath.ToSlash(link) // link modes differ between systems
		case st.Mode().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			desc += fmt.Sprintf(" %x %d", sha256.Sum256(b), st.ModTime().UnixNano())
		}
		out[rel] = desc
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sameTree(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	var diffs []string
	for p, w := range want {
		if got[p] != w {
			diffs = append(diffs, fmt.Sprintf("%s: got %q, want %q", p, got[p], w))
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			diffs = append(diffs, "unexpected "+p)
		}
	}
	if len(diffs) > 0 {
		sort.Strings(diffs)
		t.Fatalf("%s: trees differ\n%s", what, strings.Join(diffs, "\n"))
	}
}

func random(seed int64, n int) string {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return string(b)
}

// notSaved are the entries of makeWorkspace that a checkpoint must not hold.
var notSaved = []string{".tupley", "node_modules", ".env", "deploy.pem", "pkg/node_modules", "pkg/.env.local", "pkg/.tupley"}

// oddName has what is hard to quote. Windows allows neither a double quote nor a line
// break in a name.
var oddName = func() string {
	if runtime.GOOS == "windows" {
		return "odd names/ünï 'q $x .txt"
	}
	return "odd names/ünï 'q\" $x\n.txt"
}()

func makeWorkspace(t *testing.T, ws string) {
	write(t, filepath.Join(ws, "README.md"), "hello\n", 0o644)
	write(t, filepath.Join(ws, "src/deep/er/app.ts"), "export {}\n", 0o644)
	write(t, filepath.Join(ws, "src/old.ts"), "old\n", 0o644)
	write(t, filepath.Join(ws, "run.sh"), "#!/bin/sh\n", 0o755)
	write(t, filepath.Join(ws, "secretly-private.txt"), "p", 0o600)
	write(t, filepath.Join(ws, ".git-like/objects/ro"), "read only", 0o444)
	write(t, filepath.Join(ws, "empty-file"), "", 0o644)
	write(t, filepath.Join(ws, oddName), "odd", 0o644)
	write(t, filepath.Join(ws, "big.bin"), random(1, 30<<20), 0o644)
	write(t, filepath.Join(ws, "package-lock.json"), "{}", 0o644)
	for _, d := range []string{"empty/nested", "private"} {
		if err := os.MkdirAll(filepath.Join(ws, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(ws, "private"), 0o700); err != nil {
		t.Fatal(err)
	}
	for link, to := range map[string]string{"link": "src/deep/er/app.ts", "dangling": "/does/not/exist", "dirlink": "src"} {
		if err := os.Symlink(to, filepath.Join(ws, link)); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(ws, "node_modules/x/index.js"), "x", 0o644)
	write(t, filepath.Join(ws, "pkg/index.js"), "x", 0o644)
	write(t, filepath.Join(ws, "pkg/node_modules/y.js"), "x", 0o644)
	write(t, filepath.Join(ws, ".env"), "TOP=SECRET-VALUE-1\n", 0o600)
	write(t, filepath.Join(ws, "pkg/.env.local"), "TOP=SECRET-VALUE-2\n", 0o600)
	write(t, filepath.Join(ws, "deploy.pem"), "SECRET-VALUE-3\n", 0o600)
	write(t, filepath.Join(ws, "pkg/.tupley/config.json"), "SECRET-VALUE-4\n", 0o600)
}

// backend is a storage root and how to reach it.
type backend struct {
	flags []string
	env   []string
}

func fakeS3(srv *s3test.Server) backend {
	return backend{
		flags: []string{"--bucket", "s3://" + s3test.Bucket + "/team/x", "--endpoint", srv.URL, "--region", "us-east-1"},
		env:   []string{"AWS_ACCESS_KEY_ID=id", "AWS_SECRET_ACCESS_KEY=key", "AWS_SESSION_TOKEN="},
	}
}

func eachBackend(t *testing.T, fn func(t *testing.T, b backend)) {
	t.Run("file", func(t *testing.T) { fn(t, backend{flags: []string{"--dir", tempDir(t)}}) })
	t.Run("fake-s3", func(t *testing.T) {
		srv := s3test.New("team/x/")
		defer srv.Close()
		fn(t, fakeS3(srv))
		if n := srv.Deletes(); n > 0 {
			t.Errorf("%d deletes were attempted; saves must work without delete permission", n)
		}
	})
	t.Run("fake-s3-404", func(t *testing.T) {
		srv := s3test.New("")
		srv.Broad = true
		defer srv.Close()
		fn(t, fakeS3(srv))
		if n := srv.Deletes(); n > 0 {
			t.Errorf("%d deletes were attempted", n)
		}
	})
	t.Run("real-s3", func(t *testing.T) {
		root := os.Getenv("TUPLEY_TEST_S3_ROOT")
		if root == "" {
			t.Skip("set TUPLEY_TEST_S3_ROOT=s3://bucket/prefix to run against a real bucket")
		}
		flags := []string{"--bucket", strings.TrimRight(root, "/") + fmt.Sprintf("/e2e-%d", time.Now().UnixNano())}
		if r := os.Getenv("TUPLEY_TEST_S3_REGION"); r != "" {
			flags = append(flags, "--region", r)
		}
		if e := os.Getenv("TUPLEY_TEST_S3_ENDPOINT"); e != "" {
			flags = append(flags, "--endpoint", e)
		}
		// HOME changes, so point the SDK at the real credential files.
		home, _ := os.UserHomeDir()
		env := []string{}
		for k, f := range map[string]string{"AWS_SHARED_CREDENTIALS_FILE": "credentials", "AWS_CONFIG_FILE": "config"} {
			if os.Getenv(k) == "" {
				env = append(env, k+"="+filepath.Join(home, ".aws", f))
			}
		}
		fn(t, backend{flags: flags, env: env})
	})
}

const pass = "TUPLEY_PASSPHRASE=correct horse battery staple"

func TestEndToEnd(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		a := newMachine(t, append(b.env, pass)...)
		ws := filepath.Join(tempDir(t), "ws")
		makeWorkspace(t, ws)
		state := filepath.Join(a.home, ".agent/projects")
		write(t, filepath.Join(state, "s1.jsonl"), "turn 1\n", 0o600)
		single := filepath.Join(a.home, ".agent/history.jsonl")
		write(t, single, "h1\n", 0o600)

		id := a.init(ws, append(b.flags, "--state-path", "projects="+state, "--state-path", "history="+single)...)
		if !meta.ValidSessionID(id) {
			t.Fatalf("bad session ID %q", id)
		}

		// Step 1.
		tree1 := tree(t, ws, notSaved...)
		s1 := a.save(ws)
		if s1.Step != 1 || s1.Summary.Deleted != 0 || s1.Summary.Modified != 0 || s1.Coalesced != 1 {
			t.Fatalf("step 1: %+v", s1)
		}
		files := 0
		for _, d := range tree1 {
			if !strings.HasPrefix(d, "d") {
				files++
			}
		}
		if s1.Summary.Added != files {
			t.Errorf("step 1 added %d files, want %d: %v", s1.Summary.Added, files, s1.ChangedFiles)
		}
		if got := strings.Join(s1.SkippedSecrets, " "); got != ".env deploy.pem pkg/.env.local" {
			t.Errorf("skipped secrets: %s", got)
		}
		if !strings.HasPrefix(s1.Lockfiles["package-lock.json"], "sha256:") || s1.WorkspacePath != ws || s1.Host.Hostname == "" {
			t.Errorf("step record: %+v", s1)
		}

		// Step 2: add, edit in place without changing the size, delete, change a mode.
		write(t, filepath.Join(ws, "src/new.ts"), "new\n", 0o644)
		write(t, filepath.Join(ws, "README.md"), "HELLO\n", 0o644)
		os.Remove(filepath.Join(ws, "src/old.ts"))
		if err := os.Chmod(filepath.Join(ws, "run.sh"), 0o644); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(state, "s1.jsonl"), "turn 1\nturn 2\n", 0o600)
		tree2, state2 := tree(t, ws, notSaved...), tree(t, state)
		s2 := a.save(ws, "--trigger", "tool", "--tool", "Bash")
		modified, changed := 2, "README.md run.sh src/new.ts src/old.ts"
		if runtime.GOOS == "windows" { // has no executable bit to take away
			modified, changed = 1, "README.md src/new.ts src/old.ts"
		}
		if s2.Summary.Added != 1 || s2.Summary.Modified != modified || s2.Summary.Deleted != 1 ||
			strings.Join(s2.ChangedFiles, " ") != changed || s2.ToolName != "Bash" {
			t.Errorf("step 2: %+v", s2)
		}
		if s2.Summary.BytesUploaded > 1<<20 {
			t.Errorf("step 2 uploaded %d bytes; the big file must not be sent again", s2.Summary.BytesUploaded)
		}

		// Step 3: replace a directory by a file, change the big file.
		os.RemoveAll(filepath.Join(ws, "src/deep"))
		write(t, filepath.Join(ws, "src/deep"), "now a file", 0o644)
		write(t, filepath.Join(ws, "big.bin"), random(1, 30<<20)+"tail", 0o644)
		write(t, filepath.Join(state, "s1.jsonl"), "turn 1\nturn 2\nturn 3\n", 0o600)
		tree3, state3 := tree(t, ws, notSaved...), tree(t, state)
		s3 := a.save(ws)
		if s3.Summary.BytesUploaded > 15<<20 {
			t.Errorf("step 3 uploaded %d bytes for a small change to a 30 MB file", s3.Summary.BytesUploaded)
		}

		var changes []struct{ Path, Kind string }
		a.json(&changes, ws, "diff", id, "2", "3")
		if got := fmt.Sprint(changes); got != "[{big.bin modified} {src/deep added} {src/deep/er/app.ts deleted}]" {
			t.Errorf("diff 2 3: %s", got)
		}
		var log []meta.Step
		a.json(&log, ws, "log")
		if len(log) != 3 || log[0].Step != 3 || log[2].Step != 1 {
			t.Errorf("log: %+v", log)
		}

		// The first machine is gone. Restore on others: head, then step 2.
		if err := os.RemoveAll(ws); err != nil {
			t.Fatal(err)
		}
		os.RemoveAll(a.home)
		restore := func(what string, step []string, wantTree, wantState map[string]string) (*machine, string) {
			m := newMachine(t, append(b.env, pass)...)
			dir := filepath.Join(tempDir(t), "elsewhere", "ws")
			st, hist := filepath.Join(m.home, "state"), filepath.Join(m.home, "x/history.jsonl")
			args := append([]string{"restore", id, "--workspace", dir, "--state-path", "projects=" + st, "--state-path", "history=" + hist}, step...)
			out := m.ok(m.home, append(args, b.flags...)...)
			if !strings.Contains(out, "npm ci") {
				t.Errorf("%s does not mention npm ci:\n%s", what, out)
			}
			sameTree(t, what, tree(t, dir, ".tupley"), wantTree)
			if in, err := os.ReadDir(filepath.Join(dir, "dirlink")); err != nil || len(in) == 0 {
				t.Errorf("%s: the link to a directory does not work: %v", what, err)
			}
			sameTree(t, what+" state", tree(t, st), wantState)
			if h, _ := os.ReadFile(hist); string(h) != "h1\n" {
				t.Errorf("%s history: %q", what, h)
			}
			return m, dir
		}
		m3, dir3 := restore("head", nil, tree3, state3)
		restore("step 2", []string{"--step", "2"}, tree2, state2)
		m1 := newMachine(t, append(b.env, pass)...)
		dir1 := tempDir(t)
		m1.ok(dir1, append([]string{"restore", id, "--step", "1", "--state-path", "projects=" + m1.home + "/p", "--state-path", "history=" + m1.home + "/h"}, b.flags...)...)
		sameTree(t, "step 1", tree(t, dir1, ".tupley"), tree1)

		// The restored workspace continues the session, incrementally.
		write(t, filepath.Join(dir3, "more.txt"), "more", 0o644)
		s4 := m3.save(dir3)
		if s4.Step != 4 || strings.Join(s4.ChangedFiles, " ") != "more.txt" || s4.Summary.BytesUploaded > 1<<20 {
			t.Errorf("step 4: %+v", s4)
		}
		// Step 1 was restored elsewhere before that, so that copy is out of date.
		m1.fails("another writer owns this session", dir1, "save")
		var st struct {
			Owner bool
			Head  meta.Head
		}
		m1.json(&st, dir1, "status")
		if st.Owner || st.Head.Step != 4 {
			t.Errorf("status after losing the session: %+v", st)
		}

		// Fork step 2 and check that the two sessions are independent.
		var fork struct{ Session string }
		m3.json(&fork, dir3, "fork", id, "--step", "2")
		mf := newMachine(t, append(b.env, pass)...)
		dirf := tempDir(t)
		mf.ok(dirf, append([]string{"restore", fork.Session, "--state-path", "projects=" + mf.home + "/p", "--state-path", "history=" + mf.home + "/h"}, b.flags...)...)
		sameTree(t, "fork", tree(t, dirf, ".tupley"), tree2)
		sameTree(t, "fork state", tree(t, mf.home+"/p"), state2)
		if s := mf.save(dirf); s.Step != 2 || s.SessionID != fork.Session || s.Summary.Added+s.Summary.Modified+s.Summary.Deleted != 0 {
			t.Errorf("first save in the fork: %+v", s)
		}
		if s := m3.save(dir3); s.Step != 5 {
			t.Errorf("the parent moved on to step %d, want 5", s.Step)
		}
		var sessions []struct {
			ID       string
			HeadStep int
			Parent   *meta.Parent
		}
		m3.json(&sessions, dir3, "sessions")
		if len(sessions) != 2 || sessions[0].ID != fork.Session || sessions[0].Parent == nil || sessions[0].Parent.Step != 2 || sessions[1].HeadStep != 5 {
			t.Errorf("sessions: %+v", sessions)
		}
		m3.ok(dir3, "doctor")

		wrong := newMachine(t, append(b.env, "TUPLEY_PASSPHRASE=wrong")...)
		wrong.fails("passphrase is wrong", tempDir(t), append([]string{"restore", id}, b.flags...)...)
	})
}

func TestCrashBetweenSnapshotAndHead(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	m := newMachine(t, pass)
	ws, store := tempDir(t), tempDir(t)
	write(t, filepath.Join(ws, "a"), "1", 0o644)
	id := m.init(ws, "--dir", store)
	m.save(ws)
	metaDir := filepath.Join(store, "sessions", id, "meta")
	before, _ := os.ReadFile(filepath.Join(metaDir, "head.json"))

	// The snapshot and steps/000002.json can be written, head.json cannot.
	write(t, filepath.Join(ws, "a"), "2", 0o644)
	locked, mode, denied := metaDir, os.FileMode(0o500), "permission denied"
	if runtime.GOOS == "windows" { // where only a file can be read-only
		locked, mode, denied = filepath.Join(metaDir, "head.json"), 0o400, "Access is denied"
	}
	if err := os.Chmod(locked, mode); err != nil {
		t.Fatal(err)
	}
	m.fails(denied, ws, "save")
	if err := os.Chmod(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(metaDir, "steps/000002.json")); err != nil {
		t.Fatalf("the save did not get as far as the step record: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(metaDir, "head.json")); string(after) != string(before) {
		t.Fatalf("head changed: %s", after)
	}
	other := tempDir(t)
	m.ok(other, "restore", id, "--dir", store)
	if b, _ := os.ReadFile(filepath.Join(other, "a")); string(b) != "1" {
		t.Fatalf("restored %q, want step 1", b)
	}
	if s := m.save(ws); s.Step != 2 {
		t.Fatalf("next save is step %d, want 2", s.Step)
	}
}

// If the process dies after writing the head but before noting it locally, the
// next save must recognise the head as its own.
func TestCrashAfterHead(t *testing.T) {
	m := newMachine(t, pass)
	ws := tempDir(t)
	m.init(ws, "--dir", tempDir(t))
	m.save(ws)
	p := filepath.Join(ws, ".tupley/state.json")
	var old, cur map[string]string
	b, _ := os.ReadFile(p)
	json.Unmarshal(b, &old)
	m.save(ws)
	b, _ = os.ReadFile(p)
	json.Unmarshal(b, &cur)
	old["pending"] = cur["head"]
	b, _ = json.Marshal(old)
	write(t, p, string(b), 0o600)
	if s := m.save(ws); s.Step != 3 {
		t.Fatalf("step %d, want 3", s.Step)
	}
}

func TestGeneratedPassphrase(t *testing.T) {
	m := newMachine(t)
	ws, store := tempDir(t), tempDir(t)
	write(t, filepath.Join(ws, "a"), "1", 0o644)
	if out, err := exec.Command("git", "init", "-q", ws).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	out := m.ok(ws, "init", "--dir", store)
	cfgPath := filepath.Join(ws, ".tupley/config.json")
	var cfg struct{ Session, Passphrase string }
	b, _ := os.ReadFile(cfgPath)
	json.Unmarshal(b, &cfg)
	if len(cfg.Passphrase) < 50 || strings.Count(out, cfg.Passphrase) != 1 {
		t.Fatal("init must store the passphrase and print it once")
	}
	if st, _ := os.Stat(cfgPath); !private(st) {
		t.Errorf("config mode %v", st.Mode())
	}
	if b, _ := os.ReadFile(filepath.Join(ws, ".tupley/.gitignore")); strings.TrimSpace(string(b)) != "*" {
		t.Errorf(".tupley/.gitignore is %q", b)
	}
	if out, _ := exec.Command("git", "-C", ws, "status", "--porcelain").Output(); strings.Contains(string(out), ".tupley") {
		t.Errorf("git sees .tupley: %s", out)
	}
	step := m.exec(ws, "", "save", "--json")
	if step.code != 0 || strings.Contains(step.out+step.err, cfg.Passphrase) {
		t.Error("save failed or printed the passphrase")
	}
	var s meta.Step
	json.Unmarshal([]byte(step.out), &s)
	if s.Git == nil || !s.Git.Dirty || s.Git.Branch == "" {
		t.Errorf("git info: %+v", s.Git)
	}

	// Without the passphrase nothing can be restored; the variable beats the file.
	other := tempDir(t)
	m.fails("no repository passphrase", other, "restore", cfg.Session, "--dir", store)
	bad := &machine{t, m.home, []string{"TUPLEY_PASSPHRASE=wrong"}}
	bad.fails("passphrase is wrong", ws, "save")
	good := &machine{t, m.home, []string{"TUPLEY_PASSPHRASE=" + cfg.Passphrase}}
	good.ok(other, "restore", cfg.Session, "--dir", store)
	if b, _ := os.ReadFile(filepath.Join(other, ".tupley/config.json")); strings.Contains(string(b), cfg.Passphrase) {
		t.Error("restore wrote the passphrase from the environment to disk")
	}
}

func TestStorageHoldsNoPlaintext(t *testing.T) {
	m := newMachine(t, pass)
	ws, store := tempDir(t), tempDir(t)
	write(t, filepath.Join(ws, "a.txt"), strings.Repeat("PLAINTEXT-MARKER ", 100), 0o644)
	m.init(ws, "--dir", store)
	m.save(ws)
	filepath.WalkDir(store, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b, _ := os.ReadFile(p); bytes.Contains(b, []byte("PLAINTEXT-MARKER")) || bytes.Contains(b, []byte("battery staple")) {
				t.Errorf("%s holds plaintext", p)
			}
		}
		return err
	})
}

func TestIgnoreRules(t *testing.T) {
	m := newMachine(t, pass)
	ws, store := tempDir(t), tempDir(t)
	for _, p := range []string{
		"keep.txt", "target/x", "sub/__pycache__/c", "a.pyc", ".next/cache/z", ".next/build/z", ".cache/x",
		"node_modules/n", "data/big", "sub/data/kept", "sub/tmp.log", "CACHEDIR.TAG", ".env",
	} {
		write(t, filepath.Join(ws, p), "x", 0o644)
	}
	write(t, filepath.Join(ws, ".tupleyignore"), "# comment\n!node_modules/\n/data/\n!.env\n", 0o644)
	write(t, filepath.Join(ws, "sub/.tupleyignore"), "*.log\n", 0o644)
	m.init(ws, "--dir", store)
	s := m.save(ws)
	want := ".next/build/z .tupleyignore CACHEDIR.TAG keep.txt node_modules/n sub/.tupleyignore sub/data/kept"
	if got := strings.Join(s.ChangedFiles, " "); got != want {
		t.Errorf("saved %s\nwant  %s", got, want)
	}
	if s := m.save(ws, "--include-secrets"); strings.Join(s.ChangedFiles, " ") != ".env" || len(s.SkippedSecrets) != 0 {
		t.Errorf("--include-secrets: %v %v", s.ChangedFiles, s.SkippedSecrets)
	}
}

func TestChangedFilesAreCapped(t *testing.T) {
	m := newMachine(t, pass)
	ws := tempDir(t)
	for i := range 250 {
		write(t, filepath.Join(ws, fmt.Sprintf("f%03d", i)), "x", 0o644)
	}
	m.init(ws, "--dir", tempDir(t))
	if s := m.save(ws); s.Summary.Added != 250 || len(s.ChangedFiles) != 200 {
		t.Errorf("added %d, listed %d", s.Summary.Added, len(s.ChangedFiles))
	}
}

// Restoring over an existing workspace.
func TestRestoreInPlace(t *testing.T) {
	m := newMachine(t, pass)
	ws, store := tempDir(t), tempDir(t)
	makeWorkspace(t, ws)
	id := m.init(ws, "--dir", store)
	want := tree(t, ws, notSaved...)
	m.save(ws)

	outside := filepath.Join(tempDir(t), "outside")
	write(t, outside, "untouched", 0o644)
	write(t, filepath.Join(ws, "extra/new/file"), "x", 0o644)
	write(t, filepath.Join(ws, ".git-like/objects/ro"), "changed!!", 0o444)
	os.RemoveAll(filepath.Join(ws, "src")) // directory -> file
	write(t, filepath.Join(ws, "src"), "file", 0o644)
	os.Remove(filepath.Join(ws, "run.sh")) // file -> directory
	write(t, filepath.Join(ws, "run.sh/inner"), "x", 0o644)
	os.Remove(filepath.Join(ws, "README.md")) // file -> link to another file
	os.Symlink(outside, filepath.Join(ws, "README.md"))
	m.save(ws)

	m.fails("is not empty", ws, "restore", id, "--step", "1")
	m.ok(ws, "restore", id, "--step", "1", "--force")
	sameTree(t, "in place", tree(t, ws, notSaved...), want)
	if b, _ := os.ReadFile(outside); string(b) != "untouched" {
		t.Errorf("restore wrote through a symlink: %q", b)
	}
	for _, p := range []string{"node_modules/x/index.js", ".env", "deploy.pem", "pkg/.env.local"} {
		if _, err := os.Stat(filepath.Join(ws, p)); err != nil {
			t.Errorf("restore deleted %s, which no checkpoint holds", p)
		}
	}
	if s := m.save(ws); s.Step != 3 {
		t.Errorf("step after rollback: %d", s.Step)
	}
}

func TestInstall(t *testing.T) {
	m := newMachine(t, pass)
	ws, store, bin := tempDir(t), tempDir(t), tempDir(t)
	write(t, filepath.Join(ws, "pnpm-lock.yaml"), "", 0o644)
	write(t, filepath.Join(ws, "requirements.txt"), "", 0o644)
	id := m.init(ws, "--dir", store)
	m.save(ws)
	for _, tool := range []string{"pnpm", "pip"} {
		if runtime.GOOS == "windows" { // where npm and its like are .cmd files
			write(t, filepath.Join(bin, tool+".cmd"), "@echo %~n0 %*>> installed\r\n", 0o755)
			continue
		}
		write(t, filepath.Join(bin, tool), "#!/bin/sh\necho \"$(basename $0) $*\" >> installed\n", 0o755)
	}
	m.env = append(m.env, "PATH="+bin+string(os.PathListSeparator)+systemPath)
	dir := tempDir(t)
	m.ok(dir, "restore", id, "--dir", store, "--install")
	b, _ := os.ReadFile(filepath.Join(dir, "installed"))
	if strings.ReplaceAll(string(b), "\r\n", "\n") != "pnpm install --frozen-lockfile\npip install -r requirements.txt\n" {
		t.Errorf("ran %q", b)
	}
}

func TestHookCoalescing(t *testing.T) {
	m := newMachine(t, pass)
	ws := tempDir(t)
	m.init(ws, "--dir", tempDir(t))
	m.save(ws)

	// Hold the lock, as a running save does. Hook calls return at once.
	f, err := os.OpenFile(filepath.Join(ws, ".tupley/save.lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := flock.Lock(f); err != nil {
		t.Fatal(err)
	}
	hook := func(payload string) {
		t.Helper()
		if r := m.exec(ws, payload, "save", "--hook"); r.code != 0 || r.out != "" || r.err != "" {
			t.Errorf("hook: %+v", r)
		}
	}
	for i := range 5 {
		write(t, filepath.Join(ws, "f"), fmt.Sprint(i), 0o644)
		hook(`{"toolName":"Edit"}`)
	}
	f.Close()
	write(t, filepath.Join(ws, "f"), "last", 0o644)
	hook(`{"trigger":"stop","agentSessionId":"abc"}`)
	var log []meta.Step
	m.json(&log, ws, "log")
	if len(log) != 2 || log[0].Coalesced != 6 || log[0].Trigger != "stop" || log[0].AgentSessionID != "abc" {
		t.Fatalf("want one step for 6 calls: %+v", log)
	}

	// Really overlapping calls: none is lost, and the last state is saved.
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			write(t, filepath.Join(ws, fmt.Sprintf("p%d", i)), "x", 0o644)
			hook("")
		}()
	}
	wg.Wait()
	m.json(&log, ws, "log")
	total := 0
	for _, s := range log[:len(log)-2] {
		total += s.Coalesced
	}
	if total != 12 {
		b, _ := os.ReadFile(filepath.Join(m.home, ".tupley/logs/hook.log"))
		t.Errorf("steps cover %d of 12 calls\n%s", total, b)
	}
	if s := m.save(ws); s.Summary.Added+s.Summary.Modified != 0 {
		t.Errorf("the hooks missed %v", s.ChangedFiles)
	}
}

func TestAsync(t *testing.T) {
	m := newMachine(t, pass)
	ws := tempDir(t)
	m.init(ws, "--dir", tempDir(t))
	for i, args := range [][]string{{"save", "--async", "--tool", "X", "--trigger", "tool"}, {"save", "--hook", "--async"}} {
		if r := m.exec(ws, "", args...); r.code != 0 {
			t.Fatalf("%+v", r)
		}
		var st struct{ Head *meta.Head }
		for deadline := time.Now().Add(20 * time.Second); st.Head == nil || st.Head.Step != i+1; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				b, _ := os.ReadFile(filepath.Join(m.home, ".tupley/logs/hook.log"))
				t.Fatalf("step %d never came; log:\n%s", i+1, b)
			}
			m.json(&st, ws, "status")
		}
	}
}

func TestHookNeverFails(t *testing.T) {
	m := newMachine(t, pass)
	ws, store := tempDir(t), tempDir(t)
	check := func(want, dir, payload string, args ...string) {
		t.Helper()
		if r := m.exec(dir, payload, append([]string{"save", "--hook"}, args...)...); r.code != 0 || r.out != "" || r.err != "" {
			t.Errorf("hook: %+v", r)
		}
		if b, _ := os.ReadFile(filepath.Join(m.home, ".tupley/logs/hook.log")); !strings.Contains(string(b), want) {
			t.Errorf("log does not have %q:\n%s", want, b)
		}
	}
	check("is not set up", ws, "{}")
	m.init(ws, "--dir", store)
	check("not JSON", ws, "garbage")
	check("unknown flag", ws, "", "--no-such-flag")
	os.RemoveAll(store)
	write(t, store, "a file where the storage was", 0o644)
	check("hook save failed", ws, "{}")
}

func TestUnreadableFileFailsTheSave(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no permission bits on Windows, so the test cannot make a file unreadable")
	}
	if os.Getuid() == 0 {
		t.Skip("root can read everything")
	}
	m := newMachine(t, pass)
	ws := tempDir(t)
	m.init(ws, "--dir", tempDir(t))
	write(t, filepath.Join(ws, "locked"), "x", 0o000)
	m.fails("could not be read", ws, "save")
	write(t, filepath.Join(ws, ".tupleyignore"), "locked\n", 0o644)
	m.save(ws)
}

func TestInitGuards(t *testing.T) {
	m := newMachine(t, pass)
	ws, store := tempDir(t), tempDir(t)
	m.fails("no storage configured", ws, "sessions")
	m.fails("contain one another", ws, "init", "--dir", filepath.Join(ws, "store"))
	m.fails("home directory", m.home, "init", "--dir", store)
	m.fails("unknown agent", ws, "init", "--dir", store, "--agent", "nope")
	m.fails("there is no session", ws, "init", "--dir", store, "--session", meta.NewSessionID())
	id := m.init(ws, "--dir", store)
	m.fails("already belongs to", ws, "init", "--dir", store)
	m.fails("is not a session ID", ws, "restore", "../../etc", "--dir", store)
	m.fails("no saved steps", tempDir(t), "restore", id, "--dir", store)
	m.fails("no hooks", ws, "hooks", "install")
	m.save(ws)
	m.fails("steps 1 to 1, not 9", tempDir(t), "restore", id, "--dir", store, "--step", "9")

	// Attaching takes the session over.
	other := tempDir(t)
	m.init(other, "--dir", store, "--session", id)
	if s := m.save(other); s.Step != 2 {
		t.Errorf("step %d, want 2", s.Step)
	}
	m.fails("another writer", ws, "save")
}

// A sandbox configured only through the environment.
func TestEnvironmentOnly(t *testing.T) {
	id := meta.NewSessionID()
	m := newMachine(t, pass, "TUPLEY_ROOT="+engine.FileURL(tempDir(t)), "TUPLEY_SESSION="+id)
	ws := tempDir(t)
	write(t, filepath.Join(ws, "a"), "1", 0o644)
	if s := m.save(ws); s.Step != 1 || s.SessionID != id {
		t.Fatalf("%+v", s)
	}
	dir := tempDir(t)
	m.ok(dir, "restore", id)
	if s := m.save(dir); s.Step != 2 {
		t.Fatalf("%+v", s)
	}
}
