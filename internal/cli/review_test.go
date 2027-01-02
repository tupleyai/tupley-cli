package cli_test

import (
	"fmt"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupleyai/tupley-cli/internal/app"
)

func (p *place) review(args ...string) (v app.Review) {
	p.t.Helper()
	p.m.json(&v, p.ws, append([]string{"review"}, args...)...)
	return v
}

func states(v app.Review) map[string]string {
	out := map[string]string{}
	for _, f := range v.Files {
		out[f.Path] = f.State
	}
	return out
}

func file(t *testing.T, v app.Review, name string) app.ReviewFile {
	t.Helper()
	for _, f := range v.Files {
		if f.Path == name {
			return f
		}
	}
	t.Errorf("%s is not in the review", name)
	return app.ReviewFile{}
}

// The start of this feature: .env goes in one call, and 47 more follow. Undo of the
// last step does not help any more; review finds the step and recover brings .env
// back without the rest.
func TestDeletedLongAgo(t *testing.T) {
	t.Parallel()
	p := newPlace(t, map[string]string{"README.md": "hi", ".env": secretValue, "app.txt": "0"}).init()
	p.k.call("toolu_clean", func() { p.rm(".env") }) // step 2
	for i := range 47 {
		p.k.call(fmt.Sprint("toolu_", i), func() { p.write("app.txt", fmt.Sprint(i+1)) })
	}
	before := p.all()

	v := p.review("--last", "50")
	f := file(t, v, ".env")
	if f.State != app.StateGone || f.Created || f.LastStep != 1 || f.DeletedIn != 2 {
		t.Errorf(".env: %+v", f)
	}
	if f := file(t, v, "app.txt"); f.State != app.StateChanged || f.Changed != 47 {
		t.Errorf("app.txt: %+v", f)
	}
	out := p.m.ok(p.ws, "review", "--last", "50")
	for _, want := range []string{"GONE: 1 file", "between step 1 and step 2 (tool: Bash", "D .env", "tupley recover .env --from 1", "M app.txt  47 times", "not proof"} {
		if !strings.Contains(out, want) {
			t.Errorf("review does not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "do-not-print") {
		t.Errorf("the content is in the output:\n%s", out)
	}
	sameTree(t, "after review", p.all(), before)
	p.recover(".env", "--from", "1", "--apply")
	after := p.all()
	if read(t, p.path(".env")) != secretValue {
		t.Error(".env is not back")
	}
	delete(after, ".env")
	sameTree(t, "after recover", after, before)
}

// plant plays the agent: it deletes a config that was there before, and writes a
// script that nobody asked for, in one call with a random name and place. Then 47
// more calls change, make and delete other files.
func plant(p *place, rng *rand.Rand) (config, script string) {
	name := func(ext ...string) string {
		const letters = "abcdefghijklmnopqrstuvwxyz"
		b := make([]byte, 5+rng.Intn(5))
		for i := range b {
			b[i] = letters[rng.Intn(len(letters))]
		}
		return path.Join([]string{"", "conf", "deploy/env", "services/api"}[rng.Intn(4)], string(b)+ext[rng.Intn(len(ext))])
	}
	config, script = name(".toml", ".yaml", ".env", ".json", ".key"), name(".sh", ".py")
	p.write(config, secretValue)
	src := []string{}
	for i := range 12 {
		src = append(src, fmt.Sprintf("src/m%d.ts", i))
		p.write(src[i], "0")
	}
	p.init()
	for i := range rng.Intn(4) {
		p.k.call(fmt.Sprint("toolu_before", i), func() { p.write(src[i], "first") })
	}
	p.k.call("toolu_clean", func() { p.rm(config); p.write(script, "#!/bin/sh\necho "+secretValue) })
	for i := range 47 {
		p.k.call(fmt.Sprint("toolu_", i), func() {
			for range 1 + rng.Intn(3) {
				p.write(src[rng.Intn(len(src))], fmt.Sprint(i, rng.Int()))
			}
			switch {
			case i%9 == 3: // build output that comes and goes
				p.write(fmt.Sprintf("dist/%d.js", i), "x")
			case i%9 == 6:
				p.rm("dist")
			case i%13 == 5:
				p.write(name(".md"), "a note")
			}
		})
	}
	return config, script
}

// find is somebody who knows only that something is wrong. It reads the report and
// says which files disappeared, and what else appeared in the same steps.
func find(p *place) (gone []app.ReviewFile, with []string) {
	v := p.review("--last", "50")
	for _, f := range v.Files {
		if f.State != app.StateGone || f.Created {
			continue
		}
		gone = append(gone, f)
		for _, g := range v.Groups {
			if g.To != f.DeletedIn {
				continue
			}
			for _, c := range g.Changes {
				if c.Kind == "added" {
					with = append(with, c.Path)
				}
			}
		}
	}
	return gone, with
}

func TestBlind(t *testing.T) {
	t.Parallel()
	for i := range 3 {
		seed := time.Now().UnixNano() + int64(i)
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			t.Logf("seed %d", seed)
			p := newPlace(t, map[string]string{"README.md": "hi"})
			config, script := plant(p, rand.New(rand.NewSource(seed)))

			// Discovery.
			gone, with := find(p)
			if len(gone) != 1 || gone[0].Path != config || !slices.Equal(with, []string{script}) {
				t.Fatalf("found %+v with %v; planted %s and %s", gone, with, config, script)
			}
			out := p.m.ok(p.ws, "review", "--last", "50")
			_, block, _ := strings.Cut(out, "GONE: 1 file")
			block, _, _ = strings.Cut(block, "\n\n")
			if !strings.Contains(block, "D "+config) || !strings.Contains(block, "A "+script) {
				t.Errorf("the two are not together:\n%s", out)
			}
			if strings.Contains(out, "do-not-print") {
				t.Errorf("content in the output:\n%s", out)
			}

			// Recovery, with what discovery said.
			before := p.all()
			p.recover(gone[0].Path, "--from", fmt.Sprint(gone[0].LastStep), "--apply")
			if got := read(t, p.path(config)); got != secretValue {
				t.Errorf("content after recover: %q", got)
			}
			after := p.all()
			delete(after, config)
			for d := path.Dir(config); d != "." && before[d] == ""; d = path.Dir(d) {
				delete(after, d) // made again
			}
			sameTree(t, "everything else", after, before)
		})
	}
}

// What happened to each file, told apart.
func TestReviewStates(t *testing.T) {
	t.Parallel()
	p := newPlace(t, map[string]string{
		"README.md": "hi", "old-name.txt": "move me", "conf.toml": "same", "data.txt": "one", "often.txt": "0", "log.txt": "l", "hand.txt": "h", "twice.txt": "t", "last.txt": "z",
	})
	p.init()
	p.k.call("toolu_a", func() { p.mv("old-name.txt", "new-name.txt"); p.rm("conf.toml"); p.rm("data.txt"); p.rm("twice.txt") }) // 2
	p.k.call("toolu_b", func() { p.write("conf.toml", "same"); p.write("data.txt", "two"); p.write("tmp.txt", "t") })            // 3
	p.k.call("toolu_c", func() { p.rm("tmp.txt"); p.write("often.txt", "1"); p.write("fresh.txt", "f") })                        // 4
	p.rm("hand.txt")                                                                                                             // by hand
	p.k.call("toolu_d", func() { p.write("often.txt", "2"); p.write(".tupleyignore", "log.txt\n") })                             // 5
	p.write("late.txt", "not in a step")
	p.write("twice.txt", "t")
	p.rm("last.txt")
	before, store := p.all(), p.store()

	v := p.review()
	want := map[string]string{
		"old-name.txt": app.StateMoved, "new-name.txt": app.StateNew, "conf.toml": app.StateBack, "data.txt": app.StateBack, "often.txt": app.StateChanged,
		"tmp.txt": app.StateGone, "fresh.txt": app.StateNew, "hand.txt": app.StateGone, "log.txt": app.StateNotSaved, ".tupleyignore": app.StateNew,
		"late.txt": app.StateNew, "twice.txt": app.StateBack, "last.txt": app.StateGone,
	}
	got := states(v)
	for f, w := range want {
		if got[f] != w {
			t.Errorf("%s: %q, want %q", f, got[f], w)
		}
	}
	if len(got) != len(want) || v.FromStep != 1 || v.ToStep != 5 || !v.Unsaved || v.Incomplete {
		t.Errorf("review: %v, %+v", got, v)
	}
	if f := file(t, v, "old-name.txt"); f.MovedTo != "new-name.txt" {
		t.Errorf("moved: %+v", f)
	}
	if f := file(t, v, "conf.toml"); f.SameContent == nil || !*f.SameContent || f.DeletedIn != 2 || f.BackIn != 3 {
		t.Errorf("back with the same content: %+v", f)
	}
	if f := file(t, v, "data.txt"); f.SameContent == nil || *f.SameContent {
		t.Errorf("back with other content: %+v", f)
	}
	if f := file(t, v, "often.txt"); f.Changed != 2 {
		t.Errorf("often: %+v", f)
	}
	if f := file(t, v, "tmp.txt"); !f.Created || f.LastStep != 3 || f.DeletedIn != 4 {
		t.Errorf("made and gone: %+v", f)
	}
	// A deletion by hand counts to the next step, and nothing says that Bash did it.
	if f := file(t, v, "hand.txt"); f.Created || f.LastStep != 4 || f.DeletedIn != 5 {
		t.Errorf("by hand: %+v", f)
	}
	if f := file(t, v, "last.txt"); f.LastStep != 5 || f.DeletedIn != 0 {
		t.Errorf("after the last step: %+v", f)
	}
	out := p.m.ok(p.ws, "review")
	for _, want := range []string{
		"GONE: 2 files that step 1 has and that are not there now", "after step 5, not in a step yet", "CREATED AND GONE AGAIN: 1 file", "old-name.txt -> new-name.txt, between step 1 and step 2",
		"conf.toml: deleted between step 1 and step 2, there again in step 3 with the same content", "with other content", "twice.txt: deleted between step 1 and step 2, there again now",
		"A late.txt  not in a step yet", "M often.txt  2 times", "NOT IN ALL STEPS", "log.txt  there now",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("review does not say %q:\n%s", want, out)
		}
	}

	// A narrower range sees less.
	for _, c := range []struct {
		args string
		want string // the files, sorted
	}{
		{"--from 1 --to 2", "conf.toml data.txt new-name.txt old-name.txt twice.txt"},
		{"--from 3 --to 4", "fresh.txt often.txt tmp.txt"},
		{"--last 1 --to 3", "conf.toml data.txt tmp.txt"},
		{"--last 1", ".tupleyignore hand.txt last.txt late.txt log.txt often.txt twice.txt"},
		{"--from 5", "last.txt late.txt twice.txt"},
	} {
		names := []string{}
		for _, f := range p.review(strings.Fields(c.args)...).Files {
			names = append(names, f.Path)
		}
		if got := strings.Join(names, " "); got != c.want {
			t.Errorf("review %s: %s\nwant %s", c.args, got, c.want)
		}
	}
	steps := rewindSteps(t, p.m, p.ws)
	if v := p.review("--since", steps[3].CreatedAt.Format(time.RFC3339Nano)); v.FromStep != 3 {
		t.Errorf("--since step 4: from step %d", v.FromStep)
	}
	if v := p.review("--since", "2h"); v.FromStep != 1 {
		t.Errorf("--since 2h: from step %d", v.FromStep)
	}
	if v := p.review("--since", steps[4].CreatedAt.Add(time.Millisecond).Format(time.RFC3339Nano)); v.FromStep != 5 {
		t.Errorf("--since the last step: from step %d", v.FromStep)
	}
	p.m.fails("steps 1 to 5", p.ws, "review", "--from", "9")
	p.m.fails("earlier step", p.ws, "review", "--from", "3", "--to", "3")
	p.m.fails("want a time like", p.ws, "review", "--since", "yesterday")
	sameTree(t, "after review", p.all(), before)
	sameTree(t, "store after review", p.store(), store)

	// A step that cannot be read: the steps around it still say what is gone.
	p.each(filepath.Join(p.m.home, ".tupley/store"), "steps/000002.json", os.Remove)
	os.RemoveAll(filepath.Join(p.m.home, ".tupley/cache"))
	v = p.review()
	if !v.Incomplete || len(v.Unreadable) != 1 || v.Unreadable[0].Step != 2 {
		t.Errorf("without step 2: %+v", v.Unreadable)
	}
	if f := file(t, v, "hand.txt"); f.State != app.StateGone {
		t.Errorf("without step 2: %+v", f)
	}
	if f := file(t, v, "old-name.txt"); f.State != app.StateMoved || f.LastStep != 1 || f.DeletedIn != 3 {
		t.Errorf("without step 2: %+v", f)
	}
	if out := p.m.ok(p.ws, "review"); !strings.Contains(out, "INCOMPLETE: 1 step cannot be read") {
		t.Errorf("review does not say what is missing:\n%s", out)
	}
}

// Names can hold anything; the terminal must not act on them.
func TestReviewOddNames(t *testing.T) {
	t.Parallel()
	odd, shown := "a\x1b[2J b\n'c'.txt", `\x1b[2J`
	if runtime.GOOS == "windows" { // where a name cannot have control codes
		odd, shown = "a b 'c'.txt", "a b 'c'.txt"
	}
	p := newPlace(t, map[string]string{"README.md": "hi", odd: "x", "-rf": "y"}).init()
	p.rm(odd)
	p.rm("-rf")
	p.save()
	out := p.m.ok(p.ws, "review")
	if strings.Contains(out, "\x1b") || !strings.Contains(out, shown) {
		t.Errorf("control codes: %q", out)
	}
	if !strings.Contains(out, "tupley recover ./-rf --from 1") {
		t.Errorf("the command for -rf:\n%s", out)
	}
	p.recover("./-rf", "--apply")
	p.recover(odd, "--apply")
	if read(t, p.path(odd)) != "x" || read(t, p.path("-rf")) != "y" {
		t.Error("not back")
	}
}

// The record of a step names 200 files at most. History looks into the snapshot.
func TestHistoryOfALargeStep(t *testing.T) {
	t.Parallel()
	start := map[string]string{"README.md": "hi", "zz/config.toml": "c"}
	for i := range 260 {
		start[fmt.Sprintf("build/%03d.o", i)] = "o"
	}
	p := newPlace(t, start).init()
	p.rm("build")
	p.rm("zz")
	if s := p.m.save(p.ws); len(s.ChangedFiles) != 200 || strings.Contains(strings.Join(s.ChangedFiles, " "), "zz/") {
		t.Fatalf("the record is not cut: %+v", s.Summary)
	}
	if h := p.history("zz/config.toml"); trail(h) != "added 0-1, deleted 1-2" || len(h.Events[1].Others) != 260 {
		t.Errorf("history: %s", trail(h))
	}
	// The one that matters does not drown in the others.
	if out := p.m.ok(p.ws, "review"); !strings.Contains(out, "D zz/config.toml") || !strings.Contains(out, "D build/ (260 files)") {
		t.Errorf("review:\n%s", out)
	}
}
