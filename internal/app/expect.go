package app

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// pathSet is the set of paths that `tupley review --expect` allows to change.
type pathSet []*regexp.Regexp

// newPathSet reads patterns in the syntax of a .gitignore file, without negation:
//
//	logs/        a directory named logs, anywhere, and all in it
//	/logs/       only the one at the top of the workspace
//	*.log        every file with that ending, in any directory
//	tmp/**/*.md  ** stands for any number of directories
//
// A pattern with a slash before its end starts at the top of the workspace. A
// pattern that matches a directory matches everything in it.
func newPathSet(patterns []string) (pathSet, error) {
	var out pathSet
	for _, raw := range patterns {
		re, err := globRegexp(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, re)
	}
	return out, nil
}

func (s pathSet) has(rel string) bool {
	for _, re := range s {
		if re.MatchString(rel) {
			return true
		}
	}
	return false
}

func globRegexp(raw string) (*regexp.Regexp, error) {
	p := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(raw)), "./")
	if strings.HasPrefix(p, "!") {
		return nil, fmt.Errorf("--expect %q: a pattern cannot start with \"!\"; name what may change", raw)
	}
	top := strings.HasPrefix(p, "/")
	p = strings.Trim(p, "/")
	if p == "" || p == "." {
		return nil, errors.New("--expect wants a path or a pattern such as logs/ or '*.log'")
	}
	var b strings.Builder
	b.WriteString("^")
	if !top && !strings.Contains(p, "/") {
		b.WriteString("(?:.*/)?") // a bare name matches in any directory
	}
	for i := 0; i < len(p); i++ {
		rest := p[i:]
		switch {
		case strings.HasPrefix(rest, "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(rest, "**"):
			b.WriteString(".*")
			i++
		case rest[0] == '*':
			b.WriteString("[^/]*")
		case rest[0] == '?':
			b.WriteString("[^/]")
		case rest[0] == '[':
			end := strings.IndexByte(rest[1:], ']')
			if end < 1 {
				b.WriteString(`\[`)
				continue
			}
			class := rest[1 : end+1]
			if class[0] == '!' {
				class = "^" + class[1:]
			}
			b.WriteString("[" + strings.ReplaceAll(class, `\`, `\\`) + "]")
			i += end + 1
		default:
			b.WriteString(regexp.QuoteMeta(rest[:1]))
		}
	}
	b.WriteString("(?:/.*)?$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, fmt.Errorf("--expect %q is not a pattern Tupley can read", raw)
	}
	return re, nil
}
