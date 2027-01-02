package engine

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/ignorefs"
	"github.com/kopia/kopia/fs/localfs"
	"github.com/kopia/kopia/fs/virtualfs"
	"github.com/kopia/kopia/snapshot/policy"
)

// isSecretName reports whether a file with this name is skipped by default. The
// README lists these names.
func isSecretName(name string) bool {
	switch name {
	case ".env", ".npmrc", ".netrc", ".pypirc":
		return true
	case ".env.example", ".env.sample", ".env.template":
		return false
	}
	if strings.HasSuffix(name, ".pub") {
		return false
	}
	for _, p := range []string{".env.", "id_rsa", "id_ed25519", "id_ecdsa"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return strings.HasSuffix(name, ".pem") || strings.HasSuffix(name, ".key")
}

// filterDir hides Tupley's own directory and, unless disabled, secret files.
type filterDir struct {
	fs.Directory
	rel     string
	secrets func(rel string)       // called for each hidden secret; nil shows secrets
	exclude func(name string) bool // may be nil
	last    fs.Entry               // of the last step, for the modes on Windows; may be nil
}

// Mode implements fs.Entry.
func (d *filterDir) Mode() os.FileMode {
	if runtime.GOOS == "windows" {
		return modeFromWindows(d.Directory.Mode(), d.last)
	}
	return d.Directory.Mode()
}

func (d *filterDir) wrap(e, last fs.Entry) (fs.Entry, bool) {
	if e.Name() == LocalDir {
		return nil, false
	}
	rel := path.Join(d.rel, e.Name())
	if dir, ok := e.(fs.Directory); ok {
		return &filterDir{dir, rel, d.secrets, d.exclude, last}, true
	}
	if d.exclude != nil && d.exclude(e.Name()) {
		return nil, false
	}
	if d.secrets != nil && isSecretName(e.Name()) {
		d.secrets(rel)
		return nil, false
	}
	if runtime.GOOS == "windows" {
		switch e := e.(type) {
		case fs.Symlink:
			return modeLink{e, modeFromWindows(e.Mode(), last)}, true
		case fs.File:
			return modeFile{e, modeFromWindows(e.Mode(), last)}, true
		}
	}
	return e, true
}

func (d *filterDir) Child(ctx context.Context, name string) (fs.Entry, error) {
	e, err := d.Directory.Child(ctx, name)
	if err != nil {
		return nil, err
	}
	var last fs.Entry
	if l, ok := d.last.(fs.Directory); ok {
		if last, err = l.Child(ctx, name); err != nil {
			last = nil
		}
	}
	if w, ok := d.wrap(e, last); ok {
		return w, nil
	}
	return nil, fs.ErrEntryNotFound
}

func (d *filterDir) Iterate(ctx context.Context) (fs.DirectoryIterator, error) {
	it, err := d.Directory.Iterate(ctx)
	if err != nil {
		return nil, err
	}
	var last map[string]fs.Entry
	if l, ok := d.last.(fs.Directory); ok {
		if last, err = children(ctx, l); err != nil {
			last = nil // only the modes of files that Windows did not make
		}
	}
	return &filterIter{it, d, last}, nil
}

type filterIter struct {
	fs.DirectoryIterator
	d    *filterDir
	last map[string]fs.Entry
}

func (i *filterIter) Next(ctx context.Context) (fs.Entry, error) {
	for {
		e, err := i.DirectoryIterator.Next(ctx)
		if e == nil || err != nil {
			return nil, err
		}
		if w, ok := i.d.wrap(e, i.last[e.Name()]); ok {
			return w, nil
		}
	}
}

// policyTree builds the Kopia policy for one source.
func policyTree(ignoreRules []string) *policy.Tree {
	p := *policy.DefaultPolicy
	p.CompressionPolicy.CompressorName = "zstd-fastest"
	p.FilesPolicy = policy.FilesPolicy{
		// Only the documented rules decide what is skipped.
		IgnoreCacheDirectories: policy.NewOptionalBool(false),
	}
	if ignoreRules != nil {
		p.FilesPolicy.IgnoreRules = ignoreRules
		p.FilesPolicy.DotIgnoreFiles = []string{IgnoreFile}
	}
	return policy.BuildTree(map[string]*policy.Policy{".": &p}, &p)
}

// visibleFiles returns every non-directory a save of dir would capture.
func visibleFiles(ctx context.Context, dir fs.Directory, ignoreRules []string) (map[string]bool, error) {
	out := map[string]bool{}
	root := ignorefs.New(&filterDir{Directory: dir, secrets: func(string) {}}, policyTree(ignoreRules))
	var walk func(d fs.Directory, rel string) error
	walk = func(d fs.Directory, rel string) error {
		return fs.IterateEntries(ctx, d, func(_ context.Context, e fs.Entry) error {
			p := path.Join(rel, e.Name())
			if sub, ok := e.(fs.Directory); ok {
				return walk(sub, p)
			}
			out[p] = true
			return nil
		})
	}
	return out, walk(root, "")
}

// Entries stored under a name other than their own.
type (
	namedDir struct {
		fs.Directory
		name string
	}
	namedFile struct {
		fs.File
		name string
	}
)

func (d namedDir) Name() string  { return d.name }
func (f namedFile) Name() string { return f.name }

// openSource opens a path, following a symlink at the path itself only.
func openSource(p string) (fs.Entry, error) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return nil, err
	}
	return localfs.NewEntry(real)
}

// sourceEntry builds the filtered tree of a source. Last is that of the last step, or nil.
func sourceEntry(ctx context.Context, src Source, secret func(rel string), last fs.Entry) (fs.Entry, error) {
	if src.Parts == nil {
		e, err := openSource(src.Path)
		if err != nil {
			return nil, err
		}
		dir, ok := e.(fs.Directory)
		if !ok {
			return nil, fmt.Errorf("%s is not a directory", src.Path)
		}
		return &filterDir{Directory: dir, secrets: secret, last: last}, nil
	}
	var parts []fs.Entry
	then := map[string]fs.Entry{}
	if d, ok := last.(fs.Directory); ok {
		then, _ = children(ctx, d)
	}
	for _, p := range src.Parts {
		e, err := openSource(p.Path)
		if err != nil {
			return nil, err
		}
		switch e := e.(type) {
		case fs.Directory:
			f := &filterDir{Directory: e, exclude: p.Exclude, last: then[p.Name]}
			if secret != nil {
				f.secrets = func(rel string) { secret(p.Name + ":" + rel) }
			}
			parts = append(parts, namedDir{f, p.Name})
		case fs.File:
			if runtime.GOOS == "windows" {
				e = modeFile{e, modeFromWindows(e.Mode(), then[p.Name])}
			}
			parts = append(parts, namedFile{e, p.Name})
		default:
			return nil, fmt.Errorf("%s is neither a file nor a directory", p.Path)
		}
	}
	return virtualfs.NewStaticDirectory(src.Name, parts), nil
}
