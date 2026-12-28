package cli_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tupleyai/tupley-cli/internal/s3test"
)

var kindPattern = regexp.MustCompile(`^(\S+) .*/ses_\w+/(repo/(?:kopia\.\w+|x|p|q)|meta/\w+|repo/)`)

// kinds shortens a request log to "PUT repo/p" and so on.
func kinds(log []string) string {
	var out []string
	for _, l := range log {
		if m := kindPattern.FindStringSubmatch(l); m != nil {
			l = m[1] + " " + m[2]
		}
		out = append(out, l)
	}
	return strings.Join(out, ", ")
}

func position(s []string, prefix string) int {
	for i, x := range s {
		if strings.HasPrefix(x, prefix) {
			return i
		}
	}
	return -1
}

// Every request costs the agent a round trip, so their number is part of the
// behaviour.
func TestS3Requests(t *testing.T) {
	srv := s3test.New("team/x/")
	defer srv.Close()
	b := fakeS3(srv)
	m := newMachine(t, append(b.env, pass)...)
	ws := tempDir(t)
	write(t, filepath.Join(ws, "a"), "1", 0o644)
	check := func(what string, n int) []string {
		t.Helper()
		log := srv.TakeLog()
		if len(log) != n {
			t.Errorf("%s: %d requests, want %d: %s", what, len(log), n, kinds(log))
		}
		return strings.Split(kinds(log), ", ")
	}
	id := m.init(ws, b.flags...)
	check("init", 3)
	for i := range 3 {
		write(t, filepath.Join(ws, "a"), fmt.Sprint("content ", i), 0o644)
		m.save(ws)
		log := check("save", 5)
		// Nothing may point at something that is not there yet.
		x, head := position(log, "PUT repo/x"), position(log, "PUT meta/head")
		if x < position(log, "PUT repo/p") || x < position(log, "PUT repo/q") || head != 4 {
			t.Errorf("order: %v", log)
		}
	}
	m.save(ws)
	check("save without changes", 4)
	m.ok(ws, "log")
	check("log", 1)

	// After a restore the next save needs no reads either.
	n := newMachine(t, append(b.env, pass)...)
	dir := tempDir(t)
	n.ok(dir, append([]string{"restore", id}, b.flags...)...)
	srv.TakeLog()
	write(t, filepath.Join(dir, "a"), "elsewhere", 0o644)
	n.save(dir)
	check("first save after a restore", 5)

	// The cache may vanish or rot at any time.
	cache := filepath.Join(n.home, ".tupley/cache")
	os.RemoveAll(cache)
	write(t, filepath.Join(dir, "a"), "no cache", 0o644)
	if s := n.save(dir); s.Step != 6 || len(s.ChangedFiles) != 1 {
		t.Errorf("save without a cache: %+v", s)
	}
	filepath.WalkDir(cache, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && filepath.Base(p) != "head.json" {
			return os.WriteFile(p, []byte("garbage"), 0o600)
		}
		return err
	})
	write(t, filepath.Join(dir, "a"), "rotten cache", 0o644)
	if s := n.save(dir); s.Step != 7 || len(s.ChangedFiles) != 1 {
		t.Errorf("save with a damaged cache: %+v", s)
	}
	last := tempDir(t)
	n.ok(last, append([]string{"restore", id}, b.flags...)...)
	if got, _ := os.ReadFile(filepath.Join(last, "a")); string(got) != "rotten cache" {
		t.Errorf("restored %q", got)
	}
}

// When an upload fails, neither the index nor the head may be written, and the
// next save must repair everything.
func TestFailedUpload(t *testing.T) {
	for _, kind := range []string{"/repo/p", "/repo/q", "/repo/x", "/meta/steps/", "/meta/head.json"} {
		t.Run(strings.ReplaceAll(kind[1:], "/", "-"), func(t *testing.T) {
			srv := s3test.New("team/x/")
			defer srv.Close()
			b := fakeS3(srv)
			m := newMachine(t, append(b.env, pass)...)
			ws := tempDir(t)
			write(t, filepath.Join(ws, "a"), "1", 0o644)
			id := m.init(ws, b.flags...)
			m.save(ws)
			broken := true
			srv.Refuse = func(method, key string) bool { return broken && method == "PUT" && strings.Contains(key, kind) }
			before := srv.Objects()
			write(t, filepath.Join(ws, "a"), "2", 0o644)
			m.fails("AccessDenied", ws, "save")
			for k, v := range srv.Objects() {
				if strings.HasSuffix(k, "head.json") && string(v) != string(before[k]) {
					t.Error("the head moved")
				}
				if _, old := before[k]; !old && strings.Contains(k, "/repo/x") && strings.HasPrefix(kind, "/repo/") {
					t.Error("an index was written although its data is missing")
				}
			}
			broken = false
			if s := m.save(ws); s.Step != 2 || len(s.ChangedFiles) != 1 {
				t.Errorf("save after the failure: %+v", s)
			}
			n := newMachine(t, append(b.env, pass)...)
			dir := tempDir(t)
			n.ok(dir, append([]string{"restore", id}, b.flags...)...)
			if got, _ := os.ReadFile(filepath.Join(dir, "a")); string(got) != "2" {
				t.Errorf("restored %q", got)
			}
		})
	}
}

// Reading is refused, not just hidden: that must not look like an empty session.
func TestDeniedIsNotMissing(t *testing.T) {
	srv := s3test.New("team/x/")
	defer srv.Close()
	b := fakeS3(srv)
	m := newMachine(t, append(b.env, pass)...)
	ws := tempDir(t)
	write(t, filepath.Join(ws, "a"), "1", 0o644)
	id := m.init(ws, b.flags...)
	m.save(ws)
	for _, part := range []string{"head.json", "kopia.repository"} {
		srv.Refuse = func(method, key string) bool { return method == "GET" && strings.HasSuffix(key, part) }
		n := newMachine(t, append(b.env, pass)...)
		n.fails("AccessDenied", tempDir(t), append([]string{"restore", id}, b.flags...)...)
	}
}

func TestErrorsHoldNoSecrets(t *testing.T) {
	srv := s3test.New("other/")
	defer srv.Close()
	b := fakeS3(srv)
	secret, phrase := "sekrit-access-key-value", "dummy phrase for tests"
	m := newMachine(t, "TUPLEY_PASSPHRASE="+phrase, "AWS_ACCESS_KEY_ID=id", "AWS_SECRET_ACCESS_KEY="+secret, "AWS_SESSION_TOKEN=")
	for _, args := range [][]string{
		append([]string{"init", "--json"}, b.flags...),
		{"init", "--json", "--bucket", "s3://" + secret + " /" + phrase},
		{"init", "--json", "--agent", phrase, "--dir", tempDir(t)},
		{"restore", "--json", secret, "--dir", tempDir(t)},
		{"doctor", "--json", "--bucket", "s3://" + s3test.Bucket + "/" + secret, "--endpoint", srv.URL},
	} {
		r := m.exec(tempDir(t), "", args...)
		if r.code == 0 || r.out == "" {
			t.Errorf("%v: %+v", args, r)
		}
		if strings.Contains(r.out+r.err, phrase) || args[0] != "doctor" && strings.Contains(r.out+r.err, secret) {
			t.Errorf("%v printed a secret: %s%s", args, r.out, r.err)
		}
	}
}

func TestDoctorFindsMissingWriteAccess(t *testing.T) {
	srv := s3test.New("team/x/")
	defer srv.Close()
	b := fakeS3(srv)
	m := newMachine(t, append(b.env, pass)...)
	ws := tempDir(t)
	m.init(ws, b.flags...)
	m.ok(ws, "doctor")
	srv.Refuse = func(method, _ string) bool { return method == "PUT" }
	r := m.exec(ws, "", "doctor")
	if r.code == 0 || !strings.Contains(r.out, "write access") || !strings.Contains(r.out, "AccessDenied") {
		t.Errorf("%+v", r)
	}
}
