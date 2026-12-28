package reader

import (
	"fmt"
	"sort"
	"strings"
)

// maxEdits bounds the exact search for the shortest edit script. Beyond it the
// texts are first split at lines that occur once on both sides.
const maxEdits = 1000

const contextLines = 3

// unified returns a patch in unified format without file headers, and the
// number of added and deleted lines.
func unified(a, b string) (patch string, additions, deletions int) {
	al, bl := splitLines(a), splitLines(b)
	d := differ{a: make([]int32, len(al)), b: make([]int32, len(bl)), del: make([]bool, len(al)), add: make([]bool, len(bl))}
	ids := map[string]int32{}
	number := func(lines []string, out []int32) {
		for i, l := range lines {
			id, ok := ids[l]
			if !ok {
				id = int32(len(ids))
				ids[l] = id
			}
			out[i] = id
		}
	}
	number(al, d.a)
	number(bl, d.b)
	d.compare(0, len(al), 0, len(bl))

	// Runs of changed lines.
	type run struct{ a0, a1, b0, b1 int }
	var runs []run
	for i, j := 0, 0; i < len(al) || j < len(bl); {
		if (i == len(al) || !d.del[i]) && (j == len(bl) || !d.add[j]) {
			i, j = i+1, j+1
			continue
		}
		r := run{a0: i, b0: j}
		for i < len(al) && d.del[i] {
			i++
		}
		for j < len(bl) && d.add[j] {
			j++
		}
		r.a1, r.b1 = i, j
		deletions += r.a1 - r.a0
		additions += r.b1 - r.b0
		runs = append(runs, r)
	}

	var out strings.Builder
	line := func(mark byte, l string) {
		out.WriteByte(mark)
		out.WriteString(l)
		if !strings.HasSuffix(l, "\n") {
			out.WriteString("\n\\ No newline at end of file\n")
		}
	}
	for i := 0; i < len(runs); {
		j := i + 1
		for j < len(runs) && runs[j].a0-runs[j-1].a1 <= 2*contextLines {
			j++
		}
		group := runs[i:j]
		before := min(contextLines, group[0].a0)
		last := group[len(group)-1]
		after := min(contextLines, len(al)-last.a1)
		a0, b0 := group[0].a0-before, group[0].b0-before
		out.WriteString(hunkHeader(a0, last.a1+after-a0, b0, last.b1+after-b0))
		at := a0
		for _, r := range group {
			for ; at < r.a0; at++ {
				line(' ', al[at])
			}
			for ; at < r.a1; at++ {
				line('-', al[at])
			}
			for k := r.b0; k < r.b1; k++ {
				line('+', bl[k])
			}
		}
		for ; at < last.a1+after; at++ {
			line(' ', al[at])
		}
		i = j
	}
	return out.String(), additions, deletions
}

// hunkHeader takes positions counted from 0. An empty side names the line before.
func hunkHeader(a0, an, b0, bn int) string {
	if an > 0 {
		a0++
	}
	if bn > 0 {
		b0++
	}
	return fmt.Sprintf("@@ -%d,%d +%d,%d @@\n", a0, an, b0, bn)
}

// cutPatch shortens a patch to at most limit bytes. It cuts between lines and
// corrects the last header, so that the rest is still a valid patch.
func cutPatch(patch string, limit int) string {
	if len(patch) <= limit {
		return patch
	}
	limit -= 32 // the new header is never longer by more
	if limit <= 0 {
		return ""
	}
	end := strings.LastIndexByte(patch[:limit], '\n') + 1
	if strings.HasPrefix(patch[end:], `\`) { // belongs to the line before
		end = strings.LastIndexByte(patch[:max(end-1, 0)], '\n') + 1
	}
	kept := patch[:end]
	// Only headers start with "@@": all other lines have a mark in front.
	start := 0
	if !strings.HasPrefix(kept, "@@") {
		return ""
	}
	if i := strings.LastIndex(kept, "\n@@"); i >= 0 {
		start = i + 1
	}
	header, body, _ := strings.Cut(kept[start:], "\n")
	var a0, an, b0, bn int
	if _, err := fmt.Sscanf(header, "@@ -%d,%d +%d,%d @@", &a0, &an, &b0, &bn); err != nil {
		return kept[:start]
	}
	if an > 0 {
		a0--
	}
	if bn > 0 {
		b0--
	}
	an, bn = 0, 0
	changed := false
	for l := range strings.Lines(body) {
		switch l[0] {
		case ' ':
			an, bn = an+1, bn+1
		case '-':
			an, changed = an+1, true
		case '+':
			bn, changed = bn+1, true
		}
	}
	if !changed {
		return kept[:start]
	}
	return kept[:start] + hunkHeader(a0, an, b0, bn) + body
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	l := strings.SplitAfter(s, "\n")
	if l[len(l)-1] == "" {
		l = l[:len(l)-1]
	}
	return l
}

// differ marks the lines to delete from a and to add from b.
type differ struct {
	a, b     []int32
	del, add []bool
}

func (d *differ) compare(a0, a1, b0, b1 int) {
	for a0 < a1 && b0 < b1 && d.a[a0] == d.b[b0] {
		a0, b0 = a0+1, b0+1
	}
	for a0 < a1 && b0 < b1 && d.a[a1-1] == d.b[b1-1] {
		a1, b1 = a1-1, b1-1
	}
	if a0 < a1 && b0 < b1 {
		if d.myers(a0, a1, b0, b1) {
			return
		}
		if anchors := d.anchors(a0, a1, b0, b1); len(anchors) > 0 {
			for _, p := range anchors {
				d.compare(a0, p[0], b0, p[1])
				a0, b0 = p[0]+1, p[1]+1
			}
			d.compare(a0, a1, b0, b1)
			return
		}
	}
	for ; a0 < a1; a0++ {
		d.del[a0] = true
	}
	for ; b0 < b1; b0++ {
		d.add[b0] = true
	}
}

// myers is the greedy algorithm of "An O(ND) Difference Algorithm". It gives up
// after maxEdits edits.
func (d *differ) myers(a0, a1, b0, b1 int) bool {
	a, b := d.a[a0:a1], d.b[b0:b1]
	n, m := len(a), len(b)
	limit := min(n+m, maxEdits)
	if max(n-m, m-n) > limit {
		return false
	}
	v := make([]int32, 2*limit+3) // v[off+k] is the furthest x on diagonal k
	off := limit + 1
	var trace [][]int32 // for each number of edits, v[-e..e] before that round
	for e := 0; e <= limit; e++ {
		trace = append(trace, append([]int32(nil), v[off-e-1:off+e+2]...))
		for k := -e; k <= e; k += 2 {
			var x int
			if k == -e || k != e && v[off+k-1] < v[off+k+1] {
				x = int(v[off+k+1])
			} else {
				x = int(v[off+k-1]) + 1
			}
			y := x - k
			for x < n && y < m && x >= 0 && y >= 0 && a[x] == b[y] {
				x, y = x+1, y+1
			}
			v[off+k] = int32(x)
			if x >= n && y >= m {
				d.backtrack(trace, a0, b0, n, m)
				return true
			}
		}
	}
	return false
}

func (d *differ) backtrack(trace [][]int32, a0, b0, x, y int) {
	for e := len(trace) - 1; e > 0; e-- {
		v := trace[e]
		at := func(k int) int { return int(v[k+e+1]) }
		k := x - y
		if k == -e || k != e && at(k-1) < at(k+1) {
			x = at(k + 1)
			y = x - (k + 1)
			d.add[b0+y] = true
		} else {
			x = at(k - 1)
			y = x - (k - 1)
			d.del[a0+x] = true
		}
	}
}

// anchors returns lines that occur exactly once on each side and keep their
// order: the longest increasing sequence, as in a patience diff.
func (d *differ) anchors(a0, a1, b0, b1 int) [][2]int {
	type count struct{ na, nb, ai, bi int }
	seen := map[int32]*count{}
	get := func(id int32) *count {
		c := seen[id]
		if c == nil {
			c = &count{}
			seen[id] = c
		}
		return c
	}
	for i := a0; i < a1; i++ {
		c := get(d.a[i])
		c.na, c.ai = c.na+1, i
	}
	for j := b0; j < b1; j++ {
		c := get(d.b[j])
		c.nb, c.bi = c.nb+1, j
	}
	type node struct {
		at   [2]int
		prev *node
	}
	var tails []*node
	for i := a0; i < a1; i++ {
		c := seen[d.a[i]]
		if c.na != 1 || c.nb != 1 {
			continue
		}
		p := sort.Search(len(tails), func(t int) bool { return tails[t].at[1] >= c.bi })
		nd := &node{at: [2]int{i, c.bi}}
		if p > 0 {
			nd.prev = tails[p-1]
		}
		if p == len(tails) {
			tails = append(tails, nd)
		} else {
			tails[p] = nd
		}
	}
	if len(tails) == 0 {
		return nil
	}
	out := make([][2]int, len(tails))
	for nd, i := tails[len(tails)-1], len(tails)-1; nd != nil; nd, i = nd.prev, i-1 {
		out[i] = nd.at
	}
	return out
}
