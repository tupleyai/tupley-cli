package app

import "testing"

func TestExpectPatterns(t *testing.T) {
	for _, c := range []struct {
		pattern string
		yes, no []string
	}{
		{"logs/", []string{"logs/a.log", "logs/old/b.log", "src/logs/a.log"}, []string{"logs.txt", "catalogs/a"}},
		{"/logs/", []string{"logs/a.log", "logs/old/b.log"}, []string{"src/logs/a.log", "logs.txt"}},
		{"logs", []string{"logs/a.log", "src/logs/a.log", "logs"}, []string{"logs.txt", "mylogs/a"}},
		{"*.log", []string{"a.log", "logs/a.log", "x/y/z.log"}, []string{"a.log.txt", "log", "a.logs"}},
		{"logs/**", []string{"logs/a.log", "logs/x/y"}, []string{"logs", "other/logs/a"}},
		{"tmp/**/*.md", []string{"tmp/a.md", "tmp/x/y/a.md"}, []string{"tmp/a.txt", "a.md", "x/tmp/a.md"}},
		{"/notes.txt", []string{"notes.txt"}, []string{"docs/notes.txt"}},
		{"./build/", []string{"build/out.js", "src/build/out.js"}, []string{"builds/out.js"}},
		{"src/build/", []string{"src/build/out.js"}, []string{"build/out.js", "x/src/build/out.js"}},
		{"draft-?.md", []string{"draft-1.md", "docs/draft-2.md"}, []string{"draft-10.md", "draft-.md"}},
		{"v[12].txt", []string{"v1.txt", "v2.txt"}, []string{"v3.txt"}},
		{"v[!1].txt", []string{"v2.txt"}, []string{"v1.txt"}},
		{"a+b (1).txt", []string{"a+b (1).txt"}, []string{"aab (1).txt", "a+b 1.txt"}},
		{"docs/a.txt", []string{"docs/a.txt"}, []string{"x/docs/a.txt", "docs/a.txt.bak"}},
	} {
		set, err := newPathSet([]string{c.pattern})
		if err != nil {
			t.Errorf("%q: %v", c.pattern, err)
			continue
		}
		for _, p := range c.yes {
			if !set.has(p) {
				t.Errorf("%q does not match %s", c.pattern, p)
			}
		}
		for _, p := range c.no {
			if set.has(p) {
				t.Errorf("%q matches %s", c.pattern, p)
			}
		}
	}
	for _, bad := range []string{"", " ", "/", "!logs/", "."} {
		if _, err := newPathSet([]string{bad}); err == nil {
			t.Errorf("%q is accepted", bad)
		}
	}
	two, _ := newPathSet([]string{"logs/", "*.tmp"})
	if !two.has("logs/a") || !two.has("x/y.tmp") || two.has("src/app.js") {
		t.Error("two patterns do not add up")
	}
}
