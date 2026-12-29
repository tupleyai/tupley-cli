package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tupleyai/tupley-cli/internal/meta"
)

type initSecrets struct {
	SecretsSaved   bool
	SkippedSecrets []string
	IgnoredDirs    []string
}

type rewindSecrets struct {
	Changes []struct{ Path, Kind string }
	Kept    []string

	SecretsNotSaved, SecretsMissing []string
}

func (r rewindSecrets) paths() string {
	var out []string
	for _, c := range r.Changes {
		out = append(out, c.Kind+" "+c.Path)
	}
	return strings.Join(out, ", ")
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return "<" + filepath.Base(path) + " is missing>"
	}
	return string(b)
}

// In the local store a step has the secret files, so undo brings them back like
// any other file.
func TestLocalStoreSavesSecrets(t *testing.T) {
	m := newMachine(t, noAgentEnv...)
	ws := tempDir(t)
	p := func(n string) string { return filepath.Join(ws, n) }
	write(t, p(".env"), "KEY=1", 0o600)
	write(t, p("deploy/server.pem"), "pem", 0o600)
	write(t, p("app.txt"), "one", 0o644)
	write(t, p("node_modules/x/index.js"), "dep", 0o644)

	var first initSecrets
	m.json(&first, ws, "init")
	if !first.SecretsSaved || len(first.SkippedSecrets) != 0 || strings.Join(first.IgnoredDirs, " ") != "node_modules/" {
		t.Fatalf("init: %+v", first)
	}
	if out := m.ok(ws, "status"); !strings.Contains(out, "secrets     saved") {
		t.Errorf("status:\n%s", out)
	}
	s1 := m.save(ws)
	if !s1.Secrets || len(s1.SkippedSecrets) != 0 || !strings.Contains(strings.Join(s1.ChangedFiles, " "), ".env") {
		t.Fatalf("step 1: secrets=%v skipped=%v changed=%v", s1.Secrets, s1.SkippedSecrets, s1.ChangedFiles)
	}

	// One shell command removes a secret, changes another and makes a new one.
	os.Remove(p(".env"))
	write(t, p("deploy/server.pem"), "changed", 0o600)
	write(t, p("new.key"), "made later", 0o600)
	write(t, p("app.txt"), "two", 0o644)
	m.save(ws, "--trigger", "tool", "--tool", "Bash")

	// The dry run says what the real one does.
	var dry, real rewindSecrets
	m.json(&dry, ws, "undo", "--dry-run")
	want := "added .env, modified app.txt, modified deploy/server.pem, deleted new.key"
	if dry.paths() != want || len(dry.Kept) != 0 || len(dry.SecretsNotSaved) != 0 {
		t.Errorf("dry run: %s, kept %v, not saved %v\nwant     %s", dry.paths(), dry.Kept, dry.SecretsNotSaved, want)
	}
	m.json(&real, ws, "undo", "--yes")
	if real.paths() != want || len(real.Kept) != 0 || len(real.SecretsMissing) != 0 {
		t.Errorf("undo: %s, kept %v, missing %v\nwant %s", real.paths(), real.Kept, real.SecretsMissing, want)
	}
	if got := read(t, p(".env")) + " " + read(t, p("deploy/server.pem")) + " " + read(t, p("app.txt")); got != "KEY=1 pem one" {
		t.Errorf("after undo: %s", got)
	}
	if _, err := os.Lstat(p("new.key")); err == nil {
		t.Error("new.key is still there")
	}
	if st, err := os.Stat(p(".env")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf(".env mode: %v %v", st, err)
	}
	// And the undo can be undone: the state before it had the new secret.
	m.ok(ws, "rewind", "3", "--yes")
	if got := read(t, p("new.key")) + " " + read(t, p("deploy/server.pem")); got != "made later changed" {
		t.Errorf("after going forward again: %s", got)
	}
	if _, err := os.Lstat(p(".env")); err == nil {
		t.Error(".env is back, though step 3 did not have it")
	}

	// --no-secrets turns it off for this workspace, and says so.
	out := m.ok(ws, "init", "--no-secrets")
	if !strings.Contains(out, "not saved") {
		t.Errorf("init --no-secrets:\n%s", out)
	}
	if out := m.ok(ws, "status"); !strings.Contains(out, "secrets     not saved") {
		t.Errorf("status:\n%s", out)
	}
	write(t, p("new.key"), "again", 0o600)
	if s := m.save(ws); s.Secrets || strings.Join(s.SkippedSecrets, " ") != "deploy/server.pem new.key" {
		t.Errorf("after --no-secrets: secrets=%v skipped=%v", s.Secrets, s.SkippedSecrets)
	}
	m.fails("exclude each other", ws, "init", "--no-secrets", "--include-secrets")
}

// Anywhere else the secret files stay out unless asked for, and both init and
// undo say so.
func TestOtherStorageSkipsSecrets(t *testing.T) {
	m := newMachine(t, append([]string{pass}, noAgentEnv...)...)
	ws, store := tempDir(t), tempDir(t)
	p := func(n string) string { return filepath.Join(ws, n) }
	write(t, p(".env"), "KEY=1", 0o600)
	write(t, p("keep.pem"), "pem", 0o600)
	write(t, p("app.txt"), "one", 0o644)

	out := m.ok(ws, "init", "--dir", store)
	if !strings.Contains(out, "secret files such as .env are not saved") || !strings.Contains(out, "tupley init --include-secrets") {
		t.Errorf("init does not warn:\n%s", out)
	}
	if s := m.save(ws); s.Secrets || strings.Join(s.SkippedSecrets, " ") != ".env keep.pem" {
		t.Fatalf("step 1: secrets=%v skipped=%v", s.Secrets, s.SkippedSecrets)
	}
	os.Remove(p(".env"))
	write(t, p("app.txt"), "two", 0o644)
	m.save(ws, "--trigger", "tool", "--tool", "Bash")

	out = m.ok(ws, "undo", "--dry-run")
	if !strings.Contains(out, "not brought back, because step 1 did not save secret files: .env") {
		t.Errorf("dry run does not say what is lost:\n%s", out)
	}
	var r rewindSecrets
	m.json(&r, ws, "undo", "--yes")
	if strings.Join(r.SecretsNotSaved, " ") != ".env keep.pem" || strings.Join(r.SecretsMissing, " ") != ".env" || r.paths() != "modified app.txt" {
		t.Errorf("undo: %+v", r)
	}
	if _, err := os.Lstat(p(".env")); err == nil {
		t.Error(".env came back from a step that never had it")
	}
	if read(t, p("keep.pem")) != "pem" {
		t.Error("keep.pem was touched")
	}

	// Turned on for the workspace: from the next step on they are saved, here too.
	out = m.ok(ws, "init", "--include-secrets")
	if !strings.Contains(out, "secret files such as .env are saved too") {
		t.Errorf("init --include-secrets:\n%s", out)
	}
	write(t, p(".env"), "KEY=2", 0o600)
	s := m.save(ws)
	if !s.Secrets || len(s.SkippedSecrets) != 0 {
		t.Fatalf("after --include-secrets: secrets=%v skipped=%v", s.Secrets, s.SkippedSecrets)
	}
	os.Remove(p(".env"))
	m.save(ws, "--trigger", "tool", "--tool", "Bash")
	m.ok(ws, "undo", "--yes")
	if read(t, p(".env")) != "KEY=2" {
		t.Errorf(".env is %q", read(t, p(".env")))
	}
	// Going back to a step from before: its missing secrets are not treated as deleted.
	m.ok(ws, "rewind", "1", "--yes")
	if read(t, p(".env")) != "KEY=2" || read(t, p("keep.pem")) != "pem" {
		t.Errorf("a step without secrets removed them: %q %q", read(t, p(".env")), read(t, p("keep.pem")))
	}
}

// TUPLEY_SECRETS decides for a whole machine, such as a sandbox image.
func TestSecretsVariable(t *testing.T) {
	ws := tempDir(t)
	write(t, filepath.Join(ws, ".env"), "KEY=1", 0o600)
	m := newMachine(t, append([]string{"TUPLEY_SECRETS=skip"}, noAgentEnv...)...)
	m.ok(ws, "init")
	if s := m.save(ws); s.Secrets || strings.Join(s.SkippedSecrets, " ") != ".env" {
		t.Errorf("skip: secrets=%v skipped=%v", s.Secrets, s.SkippedSecrets)
	}
	m.env = append([]string{"TUPLEY_SECRETS=save"}, noAgentEnv...)
	var s meta.Step
	m.json(&s, ws, "save")
	if !s.Secrets || strings.Join(s.ChangedFiles, " ") != ".env" {
		t.Errorf("save: secrets=%v changed=%v", s.Secrets, s.ChangedFiles)
	}
	m.env = append([]string{"TUPLEY_SECRETS=yes"}, noAgentEnv...)
	m.fails("want save or skip", ws, "save")
}
