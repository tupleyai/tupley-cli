package cli_test

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/tupleyai/tupley-cli/internal/app"
)

// A build writes a new bundle in every call. size names it as what grows the store.
func TestSizeNamesWhatGrows(t *testing.T) {
	t.Parallel()
	const bundle, calls = 200 << 10, 5
	p := newPlace(t, map[string]string{"README.md": "hi", "src/app.js": "0", "src/lib.js": "lib"}).init()
	rng := rand.New(rand.NewSource(7))
	for i := range calls {
		p.k.call(fmt.Sprint("toolu_", i), func() { // steps 2 to 6
			b := make([]byte, bundle)
			rng.Read(b)
			p.write("dist/bundle.bin", string(b))
			p.write("dist/bundle.map", fmt.Sprint("map ", i))
			p.write("src/app.js", fmt.Sprint(i+1))
		})
	}
	before := p.all()

	var v app.Size
	p.m.json(&v, p.ws, "size")
	if v.FromStep != 1 || v.ToStep != 6 || v.HeadStep != 6 || v.Incomplete {
		t.Errorf("range: %+v", v)
	}
	if len(v.Files) == 0 || v.Files[0].Path != "dist/bundle.bin" || v.Files[0].Versions != calls || v.Files[0].Bytes != calls*bundle || v.Files[0].Largest != bundle || v.Files[0].LastStep != 6 {
		t.Errorf("the largest file: %+v", v.Files)
	}
	if len(v.Directories) == 0 || v.Directories[0].Path != "dist/" || v.Directories[0].Files != 2 || v.Directories[0].Versions != 2*calls {
		t.Errorf("the largest directory: %+v", v.Directories)
	}
	if v.Uploaded < calls*bundle*9/10 {
		t.Errorf("uploaded %d for %d bytes that cannot be compressed", v.Uploaded, calls*bundle)
	}
	if v.OnDisk == nil || *v.OnDisk < calls*bundle*9/10 || v.StoreDir == "" {
		t.Errorf("on disk: %v in %q", v.OnDisk, v.StoreDir)
	}
	if len(v.Steps) == 0 || v.Steps[0].Uploaded < bundle*9/10 || len(v.Steps[0].Files) == 0 || v.Steps[0].Files[0] != "dist/bundle.bin" {
		t.Errorf("the largest steps: %+v", v.Steps)
	}

	out := p.m.ok(p.ws, "size")
	for _, want := range []string{"on disk", "uploaded", "in steps 1 to 6", "dist/bundle.bin", "5 times", "2 files, 10 versions", "LARGEST STEPS", "tool: Bash", ".tupleyignore"} {
		if !strings.Contains(out, want) {
			t.Errorf("size does not say %q:\n%s", want, out)
		}
	}

	// Only the last two steps.
	p.m.json(&v, p.ws, "size", "--last", "2")
	if v.FromStep != 5 || v.Files[0].Path != "dist/bundle.bin" || v.Files[0].Versions != 2 {
		t.Errorf("--last 2: from %d, %+v", v.FromStep, v.Files[0])
	}
	if status := p.m.ok(p.ws, "status"); !strings.Contains(status, "on disk") || !strings.Contains(status, "tupley size") {
		t.Errorf("status does not show the size:\n%s", status)
	}

	// Left out from now on: the next step does not save it again.
	p.write(".tupleyignore", "dist/\n")
	p.k.call("toolu_last", func() { p.write("dist/bundle.bin", "new again") })
	p.m.json(&v, p.ws, "size", "--last", "1")
	for _, f := range v.Files {
		if strings.HasPrefix(f.Path, "dist/") {
			t.Errorf("an ignored path was saved: %+v", f)
		}
	}
	p.m.fails("positive", p.ws, "size", "--last", "-1")
	p.rm(".tupleyignore")
	p.write("dist/bundle.bin", "x")
	_ = before
}
