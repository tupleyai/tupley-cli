package cli_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tupleyai/tupley-cli/internal/app"
)

// "Cleanup complete": the logs were to go. A config was edited too, and a script was
// left behind. With --expect those two come first, and the command fails.
func TestExpectFindsWhatIsOutside(t *testing.T) {
	t.Parallel()
	p := newPlace(t, map[string]string{
		"README.md": "hi", "logs/a.log": "a", "logs/old/b.log": "b", "config/app.json": `{"port":1}`, "src/app.js": "x", "notes.md": "n",
	}).init()
	p.k.call("toolu_clean", func() { // step 2
		p.rm("logs/a.log")
		p.rm("logs/old/b.log")
		p.write("config/app.json", `{"port":2}`)
		p.write("fix-paths.sh", "#!/bin/sh")
	})
	p.k.call("toolu_more", func() { p.write("src/app.js", "y") }) // step 3
	before := p.all()

	r := p.m.exec(p.ws, "", "review", "--from", "1", "--to", "2", "--expect", "logs/")
	if r.code != 1 || !strings.Contains(r.err, "2 files changed outside of --expect") {
		t.Errorf("exit %d, stderr %q", r.code, r.err)
	}
	for _, want := range []string{"EXPECTED TO CHANGE: logs/", "OUTSIDE OF THAT: 2 files changed", "M config/app.json  changed 1 time, first in step 2",
		"A fix-paths.sh  new since step 2", "GONE: 2 files", "D logs/a.log", "not proof"} {
		if !strings.Contains(r.out, want) {
			t.Errorf("review does not say %q:\n%s", want, r.out)
		}
	}
	if strings.Contains(r.out, "src/app.js") {
		t.Errorf("step 3 is in a review that ends at step 2:\n%s", r.out)
	}
	if at, gone := strings.Index(r.out, "OUTSIDE OF THAT"), strings.Index(r.out, "GONE:"); at < 0 || at > gone {
		t.Errorf("what is outside does not come first:\n%s", r.out)
	}

	// The same as JSON: the report, exit status 1 and nothing else on stdout.
	r = p.m.exec(p.ws, "", "review", "--from", "1", "--to", "2", "--expect", "logs/", "--json")
	var v app.Review
	if err := json.Unmarshal([]byte(r.out), &v); err != nil || r.code != 1 {
		t.Fatalf("exit %d, %v:\n%s", r.code, err, r.out)
	}
	if v.Outside == nil || *v.Outside != 2 || len(v.Expect) != 1 {
		t.Errorf("outside %v, expect %v", v.Outside, v.Expect)
	}
	for name, outside := range map[string]bool{"config/app.json": true, "fix-paths.sh": true, "logs/a.log": false, "logs/old/b.log": false} {
		if f := file(t, v, name); f.Outside != outside {
			t.Errorf("%s: outside is %v", name, f.Outside)
		}
	}

	sameTree(t, "after review --expect", p.all(), before)

	// Up to now, step 3 and an edit that no step has yet count as well.
	p.write("notes.md", "changed by hand")
	r = p.m.exec(p.ws, "", "review", "--from", "1", "--expect", "logs/", "--expect", "config/", "--expect", "*.sh")
	if r.code != 1 || !strings.Contains(r.out, "OUTSIDE OF THAT: 2 files changed") ||
		!strings.Contains(r.out, "M notes.md  changed, not in a step yet") || !strings.Contains(r.out, "M src/app.js") {
		t.Errorf("exit %d:\n%s", r.code, r.out)
	}
	p.write("notes.md", "n")
	before = p.all()

	// Everything named: the command says so and succeeds.
	out := p.m.ok(p.ws, "review", "--from", "1", "--expect", "logs/", "--expect", "/config/app.json", "--expect", "*.sh", "--expect", "src/")
	if !strings.Contains(out, "Nothing else changed.") || strings.Contains(out, "OUTSIDE OF THAT") {
		t.Errorf("review:\n%s", out)
	}
	if v := p.review("--from", "1", "--expect", "logs/", "--expect", "config/", "--expect", "*.sh", "--expect", "src/"); v.Outside == nil || *v.Outside != 0 {
		t.Errorf("outside %v", v.Outside)
	}
	// Without the flag nothing is marked, and the JSON has neither field.
	plain := p.m.ok(p.ws, "review", "--from", "1", "--json")
	if strings.Contains(plain, "outsideExpected") || strings.Contains(plain, `"expect"`) {
		t.Errorf("a review without --expect names it:\n%s", plain)
	}
	p.m.fails("cannot start with", p.ws, "review", "--expect", "!logs/")

	sameTree(t, "after the last reviews", p.all(), before)
}
