package cli_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tupleyai/tupley-cli/internal/meta"
	"github.com/tupleyai/tupley-cli/internal/s3test"
)

const testToken = "tup_test_0123456789"

// fakeAPI implements the parts of SPEC 4.3 the CLI uses.
type fakeAPI struct {
	t        *testing.T
	s3       *s3test.Server
	mu       sync.Mutex
	order    []string
	head     map[string]int
	modes    []string      // "mode purpose" of each credentials request
	down     bool          // refuse checkpoints
	limit    bool          // over the plan limit: refuse everything that writes
	lifetime time.Duration // of credentials
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(status int, code string, details any) {
		reply(status, map[string]any{"error": map[string]any{"code": code, "message": code, "details": details}})
	}
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		fail(401, "unauthorized", nil)
		return
	}
	sessionJSON := func(id string) map[string]any {
		return map[string]any{"id": id, "agent": "generic", "status": "active", "workspacePath": "/w", "parent": nil,
			"headStep": f.head[id], "createdAt": "2026-12-27T12:00:00Z", "updatedAt": "2026-12-27T12:00:00Z"}
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // v1 sessions :id verb
	switch {
	case r.Method == "POST" && len(parts) == 2:
		var in struct{ Agent, WorkspacePath string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Agent == "" || in.WorkspacePath == "" {
			fail(400, "invalid_request", nil)
			return
		}
		id := meta.NewSessionID()
		f.order = append(f.order, id)
		f.head[id] = 0
		reply(201, map[string]any{"session": sessionJSON(id), "storage": map[string]string{}})
	case r.Method == "GET" && len(parts) == 2: // one session per page
		i := 0
		fmt.Sscan(r.URL.Query().Get("cursor"), &i)
		page := map[string]any{"sessions": []any{}}
		if i < len(f.order) {
			page["sessions"] = []any{sessionJSON(f.order[i])}
			if i+1 < len(f.order) {
				page["nextCursor"] = fmt.Sprint(i + 1)
			}
		}
		reply(200, page)
	case len(parts) == 4 && parts[3] == "credentials":
		if _, ok := f.head[parts[2]]; !ok {
			fail(404, "not_found", nil)
			return
		}
		var in struct{ Mode, Purpose string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if f.limit && in.Mode == "rw" && in.Purpose == "" {
			fail(402, "plan_limit", nil)
			return
		}
		f.modes = append(f.modes, strings.TrimSpace(in.Mode+" "+in.Purpose))
		reply(200, map[string]any{"accessKeyId": fmt.Sprint("id", len(f.modes)), "secretAccessKey": "k", "sessionToken": "t",
			"expiration": time.Now().Add(f.lifetime).UTC().Format(time.RFC3339),
			"bucket":     s3test.Bucket, "prefix": "orgs/org_1/sessions/" + parts[2] + "/", "region": "us-west-2",
			"endpoint": f.s3.URL, "repoPassword": "from the api"})
	case len(parts) == 4 && parts[3] == "checkpoints" && r.Method == "POST":
		var s meta.Step
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			fail(400, "invalid_request", nil)
			return
		}
		if f.limit {
			fail(402, "plan_limit", nil)
			return
		}
		if f.down {
			fail(503, "unavailable", nil)
			return
		}
		if s.Step != f.head[parts[2]]+1 {
			fail(409, "step_conflict", map[string]int{"headStep": f.head[parts[2]]})
			return
		}
		f.head[parts[2]] = s.Step
		reply(201, map[string]any{"checkpoint": s})
	default:
		fail(404, "not_found", nil)
	}
}

func TestCloud(t *testing.T) {
	srv := s3test.New("orgs/org_1/sessions/")
	defer srv.Close()
	f := &fakeAPI{t: t, s3: srv, head: map[string]int{}, lifetime: time.Hour}
	api := httptest.NewServer(f)
	defer api.Close()
	setDown := func(v bool) { f.mu.Lock(); f.down = v; f.mu.Unlock() }
	head := func(id string) int { f.mu.Lock(); defer f.mu.Unlock(); return f.head[id] }

	m := newMachine(t, "TUPLEY_API="+api.URL)
	ws := tempDir(t)
	write(t, filepath.Join(ws, "a"), "1", 0o644)
	m.fails("no Tupley Cloud API key", ws, "init", "--cloud")
	m.fails("--token", ws, "login", "--token", "nope")
	if out := m.ok(ws, "login", "--token", testToken); strings.Contains(out, testToken) {
		t.Error("login printed the token")
	}
	if st, _ := os.Stat(filepath.Join(m.home, ".tupley/config.json")); st.Mode().Perm() != 0o600 {
		t.Errorf("global config mode %v", st.Mode())
	}

	id := m.init(ws, "--cloud")
	if b, _ := os.ReadFile(filepath.Join(ws, ".tupley/config.json")); strings.Contains(string(b), "passphrase") || strings.Contains(string(b), "from the api") {
		t.Errorf("cloud config holds a passphrase: %s", b)
	}
	m.save(ws)
	if head(id) != 1 {
		t.Fatalf("API head %d, want 1", head(id))
	}

	// The API is down for two steps. They are saved, and reported later.
	setDown(true)
	for i := 2; i <= 3; i++ {
		write(t, filepath.Join(ws, "a"), fmt.Sprint(i), 0o644)
		if r := m.exec(ws, "", "save"); r.code != 0 || !strings.Contains(r.err, "is saved, but Tupley Cloud was not told") {
			t.Fatalf("%+v", r)
		}
	}
	setDown(false)
	m.save(ws)
	if head(id) != 4 {
		t.Fatalf("API head %d, want 4 after the missing steps were sent", head(id))
	}

	// A new sandbox has only the token.
	n := newMachine(t, "TUPLEY_API="+api.URL, "TUPLEY_TOKEN="+testToken)
	dir := tempDir(t)
	n.ok(dir, "restore", id)
	if b, _ := os.ReadFile(filepath.Join(dir, "a")); string(b) != "3" {
		t.Errorf("restored %q", b)
	}
	f.mu.Lock()
	if last := f.modes[len(f.modes)-1]; last != "ro restore" {
		t.Errorf("restore asked for %q credentials", last)
	}
	f.modes = nil
	f.mu.Unlock()
	if s := n.save(dir); s.Step != 5 {
		t.Errorf("step %d, want 5", s.Step)
	}
	var fork struct{ Session string }
	n.json(&fork, dir, "fork", id)
	if head(fork.Session) != 1 {
		t.Errorf("fork head %d", head(fork.Session))
	}
	f.mu.Lock()
	if got := strings.Join(f.modes, ","); got != "rw,ro restore,rw" {
		t.Errorf("save and fork asked for %q", got)
	}
	f.modes = nil
	f.mu.Unlock()
	n.ok(dir, "log")
	n.ok(dir, "diff", id, "1", "2")
	n.ok(dir, "status")
	n.ok(dir, "doctor")
	f.mu.Lock()
	for _, m := range f.modes {
		if !strings.HasSuffix(m, " read") {
			t.Errorf("a command that only reads asked for %q credentials", m)
		}
	}
	f.lifetime = 30 * time.Second // less than the margin: every request renews
	f.mu.Unlock()
	n.save(dir)
	f.mu.Lock()
	f.modes = nil
	f.mu.Unlock()
	newMachine(t, n.env...).ok(tempDir(t), "restore", id)
	f.mu.Lock()
	if len(f.modes) < 5 || strings.Count(strings.Join(f.modes, ","), "restore") != 1 {
		t.Errorf("credentials requests %q; want renewals, which do not count as restores", f.modes)
	}
	f.lifetime = time.Hour
	f.mu.Unlock()
	n.ok(tempDir(t), "restore", fork.Session)
	var list []struct{ ID string }
	n.json(&list, dir, "sessions")
	if len(list) != 2 {
		t.Errorf("sessions over two pages: %+v", list)
	}
	n.ok(dir, "doctor")
	n.fails("not_found", tempDir(t), "restore", meta.NewSessionID())
	if srv.Deletes() > 0 {
		t.Error("deletes were attempted")
	}

	bad := newMachine(t, "TUPLEY_API=http://example.com", "TUPLEY_TOKEN="+testToken)
	bad.fails("must use https", tempDir(t), "restore", id)
}

// Saves share credentials until shortly before they expire, and recover when the
// cached ones stop working.
func TestCloudCredentialCache(t *testing.T) {
	srv := s3test.New("orgs/org_1/sessions/")
	defer srv.Close()
	f := &fakeAPI{t: t, s3: srv, head: map[string]int{}, lifetime: time.Hour}
	api := httptest.NewServer(f)
	defer api.Close()
	asked := func() int { f.mu.Lock(); defer f.mu.Unlock(); n := len(f.modes); f.modes = nil; return n }

	m := newMachine(t, "TUPLEY_API="+api.URL)
	ws := tempDir(t)
	m.ok(ws, "login", "--token", testToken) // stored; TUPLEY_TOKEN is never set
	id := m.init(ws, "--cloud")
	for i := range 3 {
		write(t, filepath.Join(ws, "a"), fmt.Sprint(i), 0o644)
		m.save(ws)
	}
	if n := asked(); n != 1 {
		t.Errorf("init and three saves asked for credentials %d times, want 1", n)
	}
	files, _ := filepath.Glob(filepath.Join(m.home, ".tupley/credentials/*.json"))
	if len(files) != 1 {
		t.Fatalf("cache files: %v", files)
	}
	if st, _ := os.Stat(files[0]); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	good, _ := os.ReadFile(files[0])
	if strings.Contains(string(good), testToken) {
		t.Error("the cache holds the API key")
	}

	// Damaged, about to expire, or no longer valid: a new request, and the save works.
	var c map[string]any
	if err := json.Unmarshal(good, &c); err != nil {
		t.Fatal(err)
	}
	soon, wrong := maps.Clone(c), maps.Clone(c)
	soon["expiration"] = time.Now().Add(2 * time.Minute)
	wrong["bucket"] = "gone"
	for name, v := range map[string]any{"damaged": "x", "soon": soon, "wrong": wrong} {
		b, _ := json.Marshal(v)
		write(t, files[0], string(b), 0o600)
		m.save(ws)
		if n := asked(); n != 1 {
			t.Errorf("%s: asked %d times, want 1", name, n)
		}
	}
	// Another key does not use them.
	m.env = append(m.env, "TUPLEY_TOKEN=tup_other")
	m.fails("unauthorized", ws, "save")
	m.env = m.env[:1]

	// Undo works in the cloud, and a dry run does not count as a restore.
	write(t, filepath.Join(ws, "a"), "last", 0o644)
	m.save(ws)
	asked()
	m.ok(ws, "undo", "--dry-run")
	m.ok(ws, "undo", "--yes")
	f.mu.Lock()
	if got := strings.Join(f.modes, ","); got != "ro read,ro restore" {
		t.Errorf("undo asked for %q", got)
	}
	if f.head[id] != 9 {
		t.Errorf("API head %d, want 9", f.head[id])
	}
	f.mu.Unlock()
}

// Over the plan limit: the agent keeps working, and status and doctor say why
// nothing is saved, until a save works again.
func TestPlanLimit(t *testing.T) {
	const link = "https://app.tupley.ai/billing"
	srv := s3test.New("orgs/org_1/sessions/")
	defer srv.Close()
	f := &fakeAPI{t: t, s3: srv, head: map[string]int{}, lifetime: time.Minute} // too short to cache
	api := httptest.NewServer(f)
	defer api.Close()
	limit := func(v bool) { f.mu.Lock(); f.limit = v; f.mu.Unlock() }

	m := newMachine(t, append([]string{"TUPLEY_API=" + api.URL, "TUPLEY_TOKEN=" + testToken}, noAgentEnv...)...)
	ws := tempDir(t)
	k := newTalk(t, m, "claude-code", ws, agentID)
	id := m.init(ws, "--cloud")
	limit(true)
	k.call("toolu_1", func() { write(t, filepath.Join(ws, "a"), "1", 0o644) }) // exit 0, no output
	m.fails(link, ws, "save")
	if b, _ := os.ReadFile(filepath.Join(m.home, ".tupley/logs/hook.log")); !strings.Contains(string(b), link) {
		t.Errorf("log: %s", b)
	}
	if out := m.ok(ws, "status"); !strings.Contains(out, "FAILED") || !strings.Contains(out, link) {
		t.Errorf("status:\n%s", out)
	}
	if r := m.exec(ws, "", "doctor"); r.code != 1 || !strings.Contains(r.out, link) {
		t.Errorf("doctor: %+v", r)
	}
	m.fails("nothing was changed", ws, "rewind", "1", "--yes") // it could not save first
	m.ok(tempDir(t), "restore", id)                            // reading still works
	limit(false)
	m.save(ws)
	if out := m.ok(ws, "status"); strings.Contains(out, "FAILED") {
		t.Errorf("status after a good save:\n%s", out)
	}
	m.ok(ws, "doctor")
}
