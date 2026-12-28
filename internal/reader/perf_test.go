package reader

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
	"github.com/tupleyai/tupley-cli/internal/s3test"
)

// TestPerformance prints timings against S3 with a delay on every request:
//
//	TUPLEY_PERF_STEPS=300 go test ./internal/reader -run Performance -v
func TestPerformance(t *testing.T) {
	steps, _ := strconv.Atoi(os.Getenv("TUPLEY_PERF_STEPS"))
	if steps == 0 {
		t.Skip("set TUPLEY_PERF_STEPS")
	}
	srv, loc := s3Setup(t)
	sv := newSaver(t, loc)
	for i := range 3000 {
		var b strings.Builder
		for j := range 100 {
			fmt.Fprintf(&b, "line %d of file %d %x\n", j, i, i*7919+j*104729)
		}
		sv.write(fmt.Sprintf("src/m%02d/f%d.ts", i%60, i), b.String())
	}
	p := filepath.Join(t.TempDir(), "p")
	sv.state = []engine.Part{{Name: "claude-projects", Path: p}}
	var talk strings.Builder
	for i := range steps {
		fmt.Fprintf(&talk, `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t%d","name":"Bash","input":{"command":"%x"}}]}}`+"\n", i, strings.Repeat(fmt.Sprint(i), 500))
		fmt.Fprintf(&talk, `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t%d","content":"%s"}]}}`+"\n", i, strings.Repeat(fmt.Sprint("out ", i), 500))
		write(t, filepath.Join(p, claudeID+".jsonl"), talk.String())
		sv.write(fmt.Sprintf("src/m%02d/f%d.ts", i%60, i%3000), fmt.Sprint("changed ", i))
		sv.save("tool", func(s *meta.Step) { s.Agent, s.AgentSessionID = "claude-code", claudeID })
	}
	const delay = 30 * time.Millisecond
	target, _ := url.Parse(srv.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var requests atomic.Int64
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		time.Sleep(delay)
		proxy.ServeHTTP(w, r)
	}))
	defer slow.Close()
	loc, _ = engine.ParseLocation("s3://"+s3test.Bucket+"/"+prefix, slow.URL, "us-west-2")
	t.Logf("%d steps, %v per request, transcript %d KB", steps, delay, talk.Len()>>10)
	events := []ev{
		{"op": "tree", "step": steps}, {"op": "file", "step": steps, "path": "src/m07/f7.ts"},
		{"op": "diff", "step": steps}, {"op": "conversation", "step": steps},
		{"op": "tree", "step": 2, "path": "src/m03"}, {"op": "diff", "step": 1},
	}
	for _, e := range events {
		fresh, err := New(filepath.Join(t.TempDir(), "c"), log.New(io.Discard, "", 0))
		if err != nil {
			t.Fatal(err)
		}
		fresh.locate = func(Request) (engine.Location, error) { return loc, nil }
		line := fmt.Sprintf("%-12s step %-4d", e["op"], e["step"])
		for _, what := range []string{"cold", "again"} {
			requests.Store(0)
			start := time.Now()
			if a := ask(t, fresh, e); a.Error != nil {
				t.Fatal(a.Error)
			}
			line += fmt.Sprintf("  %s %4d ms, %3d requests", what, time.Since(start).Milliseconds(), requests.Load())
		}
		t.Log(line)
	}
	s, _ := New(filepath.Join(t.TempDir(), "c"), log.New(io.Discard, "", 0))
	s.locate = func(Request) (engine.Location, error) { return loc, nil }
	ask(t, s, ev{"op": "tree", "step": steps / 2})
	for _, e := range events {
		requests.Store(0)
		start := time.Now()
		ask(t, s, e)
		t.Logf("%-12s step %-4d  first time in an open session %4d ms, %d requests", e["op"], e["step"], time.Since(start).Milliseconds(), requests.Load())
	}
}
