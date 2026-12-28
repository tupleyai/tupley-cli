package reader

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// apply applies a patch strictly: every context and deleted line, position and
// count must be right. It returns the text up to the end of the last hunk, and
// how much of a that covers.
func apply(t *testing.T, a, patch string) (string, int) {
	t.Helper()
	al := splitLines(a)
	var out strings.Builder
	at, outLines := 0, 0
	lines := splitLines(patch)
	for i := 0; i < len(lines); {
		var a0, an, b0, bn int
		if _, err := fmt.Sscanf(lines[i], "@@ -%d,%d +%d,%d @@", &a0, &an, &b0, &bn); err != nil {
			t.Fatalf("bad header %q", lines[i])
		}
		i++
		if an > 0 {
			a0--
		}
		if bn > 0 {
			b0--
		}
		if a0 < at {
			t.Fatal("hunks overlap")
		}
		for ; at < a0; at++ {
			out.WriteString(al[at])
			outLines++
		}
		if outLines != b0 {
			t.Fatalf("new side starts at %d, want %d", outLines, b0)
		}
		for ; i < len(lines) && !strings.HasPrefix(lines[i], "@@"); i++ {
			l := lines[i][1:]
			if i+1 < len(lines) && lines[i+1][0] == '\\' {
				l = strings.TrimSuffix(l, "\n")
			}
			switch lines[i][0] {
			case ' ', '-':
				if al[at] != l {
					t.Fatalf("line %d is %q, patch has %q", at, al[at], l)
				}
				at++
				an--
				if lines[i][0] == '-' {
					continue
				}
			case '\\':
				continue
			}
			out.WriteString(l)
			outLines++
			bn--
		}
		if an != 0 || bn != 0 {
			t.Fatalf("wrong counts, off by %d and %d", an, bn)
		}
	}
	return out.String(), at
}

func checkDiff(t *testing.T, a, b string) (string, int, int) {
	t.Helper()
	p, add, del := unified(a, b)
	got, at := apply(t, a, p)
	if got += strings.Join(splitLines(a)[at:], ""); got != b {
		t.Fatalf("the patch gives the wrong text\n%.300q\n%.300q\n%.300s", a, b, p)
	}
	for _, limit := range []int{0, 40, len(p) / 3, len(p) / 2, len(p) - 1} {
		if c := cutPatch(p, limit); len(c) > max(limit, 0) {
			t.Fatalf("cut to %d gives %d", limit, len(c))
		} else {
			apply(t, a, c)
		}
	}
	return p, add, del
}

func TestUnified(t *testing.T) {
	p, add, del := checkDiff(t, "1\n2\n3\n4\n5\n6\n7\n8\n9\n", "1\n2\n3\n4\nfive\n6\n7\n8\n9\n10")
	want := "@@ -2,8 +2,9 @@\n 2\n 3\n 4\n-5\n+five\n 6\n 7\n 8\n 9\n+10\n\\ No newline at end of file\n"
	if p != want || add != 2 || del != 1 {
		t.Errorf("%d %d\n%s", add, del, p)
	}
	if p, _, _ := checkDiff(t, "", "a\nb\n"); p != "@@ -0,0 +1,2 @@\n+a\n+b\n" {
		t.Error(p)
	}
	if p, _, _ := checkDiff(t, "a", ""); p != "@@ -1,1 +0,0 @@\n-a\n\\ No newline at end of file\n" {
		t.Error(p)
	}
	if p, _, _ := checkDiff(t, "same", "same"); p != "" {
		t.Error(p)
	}
	checkDiff(t, "a\n", "a")
}

func TestUnifiedRandom(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	text := func(n, alphabet int) []string {
		l := make([]string, n)
		for i := range l {
			l[i] = fmt.Sprintf("%d\n", r.Intn(alphabet))
		}
		return l
	}
	lcs := func(a, b []string) int {
		row := make([]int, len(b)+1)
		for _, x := range a {
			diag := 0
			for j, y := range b {
				up := row[j+1]
				if x == y {
					row[j+1] = diag + 1
				} else {
					row[j+1] = max(up, row[j])
				}
				diag = up
			}
		}
		return row[len(b)]
	}
	for range 3000 {
		a, b := text(r.Intn(25), 1+r.Intn(12)), text(r.Intn(25), 1+r.Intn(12))
		_, add, del := checkDiff(t, strings.Join(a, ""), strings.Join(b, ""))
		if n := lcs(a, b); del != len(a)-n || add != len(b)-n {
			t.Fatalf("+%d -%d is not the shortest, common %d of %d and %d", add, del, n, len(a), len(b))
		}
	}
	// More edits than the exact search allows.
	a := text(30_000, 1<<30)
	b := append([]string(nil), a...)
	for i := 0; i < len(b); i += 10 {
		b[i] = fmt.Sprintf("new %d\n", i)
	}
	if _, add, del := checkDiff(t, strings.Join(a, ""), strings.Join(b, "")); add != 3000 || del != 3000 {
		t.Errorf("+%d -%d", add, del)
	}
	checkDiff(t, strings.Join(text(5000, 3), ""), strings.Join(text(5000, 3), ""))
}
