package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/kopia/kopia/repo/blob"
)

// noWrites fails the test on any attempt to change the storage.
type noWrites struct {
	blob.Storage
	t     *testing.T
	reads *atomic.Int64
}

func (s noWrites) GetBlob(ctx context.Context, id blob.ID, offset, length int64, out blob.OutputBuffer) error {
	s.reads.Add(1)
	return s.Storage.GetBlob(ctx, id, offset, length, out)
}

func (s noWrites) PutBlob(_ context.Context, id blob.ID, _ blob.Bytes, _ blob.PutOptions) error {
	s.t.Errorf("write of %s", id)
	return errors.New("write")
}

func (s noWrites) DeleteBlob(_ context.Context, id blob.ID) error {
	s.t.Errorf("delete of %s", id)
	return errors.New("delete")
}

func (s noWrites) ExtendBlobRetention(_ context.Context, id blob.ID, _ blob.ExtendOptions) error {
	s.t.Errorf("change of %s", id)
	return errors.New("change")
}

func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		st, _ := d.Info()
		out[p] = fmt.Sprint(len(b), st.ModTime(), string(b))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReaderNeverWrites(t *testing.T) {
	ctx := context.Background()
	dir, src := t.TempDir(), t.TempDir()
	k, err := open(t, dir, "p", false)
	if err != nil {
		t.Fatal(err)
	}
	// Kopia compacts its snapshot records on a load when there are more than 128.
	prev := map[string]string{}
	first := ""
	for i := range 135 {
		os.WriteFile(filepath.Join(src, "a"), fmt.Append(nil, "text ", i), 0o600)
		res, err := k.Save(ctx, []Source{{Name: "workspace", Path: src}}, SaveOptions{})
		if err != nil {
			t.Fatal(err)
		}
		prev = res.Snapshots
		if first == "" {
			first = prev["workspace"]
		}
	}
	before := files(t, dir)
	var reads atomic.Int64
	r, err := OpenReader(ctx, Location{Dir: dir}, "p", ReaderConfig{CacheDir: t.TempDir(),
		wrap: func(st blob.Storage) blob.Storage { return noWrites{st, t, &reads} }})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{first: "text 0", prev["workspace"]: "text 134"} {
		e, err := r.Stat(ctx, id, "a")
		if err != nil {
			t.Fatal(err)
		}
		if b, err := e.Read(ctx, 100); err != nil || string(b) != want {
			t.Errorf("%q %v", b, err)
		}
	}
	if c, more, err := r.Changes(ctx, first, prev["workspace"], 10); err != nil || more || len(c) != 1 {
		t.Errorf("%v %v %v", c, more, err)
	}
	if _, err := r.List(ctx, "0123456789abcdef0123456789abcdef", ""); !errors.Is(err, ErrNoSnapshot) {
		t.Errorf("unknown snapshot: %v", err)
	}
	if err := r.Close(ctx); err != nil {
		t.Error(err)
	}
	if reads.Load() == 0 {
		t.Error("the storage under test was not used")
	}
	if !reflect.DeepEqual(before, files(t, dir)) {
		t.Error("the repository directory changed")
	}
	if err := (refuseWrites{}).PutBlob(ctx, "x", nil, blob.PutOptions{}); !errors.Is(err, ErrReadOnly) {
		t.Error(err)
	}
}

func TestReaderOpenErrors(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	if _, err := OpenReader(ctx, Location{Dir: dir}, "p", ReaderConfig{CacheDir: t.TempDir()}); !errors.Is(err, ErrNoRepository) {
		t.Errorf("nothing there: %v", err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("the directory was created")
	}
	os.Mkdir(dir, 0o700)
	if _, err := OpenReader(ctx, Location{Dir: dir}, "p", ReaderConfig{CacheDir: t.TempDir()}); !errors.Is(err, ErrNoRepository) {
		t.Errorf("empty directory: %v", err)
	}
	if _, err := open(t, dir, "p", false); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenReader(ctx, Location{Dir: dir}, "q", ReaderConfig{CacheDir: t.TempDir()}); !errors.Is(err, ErrBadPassword) {
		t.Errorf("wrong passphrase: %v", err)
	}
}

func TestBlockCache(t *testing.T) {
	c := NewBlockCache(10)
	for i := range int64(4) {
		c.put(blockKey{"b", i}, bytes.Repeat([]byte{1}, 4))
		c.get(blockKey{"b", 0})
	}
	if _, ok := c.get(blockKey{"b", 0}); !ok || c.Size() != 8 {
		t.Errorf("block 0 kept: %v, size %d", ok, c.Size())
	}
	if _, ok := c.get(blockKey{"b", 1}); ok {
		t.Error("the oldest block was kept")
	}
}
