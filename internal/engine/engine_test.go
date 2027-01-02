package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func open(t *testing.T, dir, password string, readOnly bool) (*Kopia, error) {
	t.Helper()
	k := NewKopia(Config{CacheDir: t.TempDir(), ReadOnly: readOnly})
	err := k.Open(context.Background(), Location{Dir: dir}, password)
	if err == nil {
		t.Cleanup(func() { k.Close(context.Background()) })
	}
	return k, err
}

func TestOpen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	if _, err := open(t, dir, "p", true); !errors.Is(err, ErrNoRepository) {
		t.Errorf("read-only open of nothing: %v", err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("read-only open created the directory")
	}
	if _, err := open(t, dir, "", false); err == nil {
		t.Error("empty passphrase accepted")
	}
	if _, err := open(t, dir, "p", false); err != nil {
		t.Fatal(err)
	}
	if _, err := open(t, dir, "p", false); err != nil {
		t.Errorf("second open: %v", err)
	}
	if _, err := open(t, dir, "q", false); !errors.Is(err, ErrBadPassword) {
		t.Errorf("wrong passphrase: %v", err)
	}
}

func TestCanceledSaveLeavesNothing(t *testing.T) {
	k, err := open(t, t.TempDir(), "p", false)
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "a"), []byte("x"), 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := k.Save(ctx, []Source{{Name: "workspace", Path: src}}, SaveOptions{}); err == nil {
		t.Fatal("canceled save succeeded")
	}
	if _, err := k.Save(context.Background(), []Source{{Name: "workspace", Path: src}}, SaveOptions{}); err != nil {
		t.Fatalf("save after a canceled one: %v", err)
	}
}

func TestPartsAndTargets(t *testing.T) {
	ctx := context.Background()
	k, err := open(t, t.TempDir(), "p", false)
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "d/sub"), 0o755)
	os.WriteFile(filepath.Join(src, "d/sub/f"), []byte("in dir"), 0o600)
	os.WriteFile(filepath.Join(src, "file"), []byte("alone"), 0o640)
	res, err := k.Save(ctx, []Source{{Name: StateSource, Parts: []Part{{Name: "one", Path: src + "/d"}, {Name: "two", Path: src + "/file"}}}}, SaveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	id := res.Snapshots[StateSource]
	out := t.TempDir()
	if err := k.Restore(ctx, id, map[string]string{StateSource + "/one": out + "/x"}, RestoreOptions{}); err == nil {
		t.Error("restore with a missing target succeeded")
	}
	if _, err := os.Stat(out + "/x"); err == nil {
		t.Error("the failed restore wrote something")
	}
	err = k.Restore(ctx, id, map[string]string{StateSource + "/one": out + "/x", StateSource + "/two": out + "/new/y"}, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(out + "/x/sub/f")
	b, _ := os.ReadFile(out + "/new/y")
	st, _ := os.Stat(out + "/new/y")
	if string(a) != "in dir" || string(b) != "alone" || runtime.GOOS != "windows" && st.Mode().Perm() != 0o640 { // no such bits there
		t.Errorf("%q %q %v", a, b, st.Mode())
	}
}

func TestParseLocation(t *testing.T) {
	l, err := ParseLocation("s3://b/p/q/", "https://h:1", "eu-west-1")
	if err != nil || !reflect.DeepEqual(l, Location{Bucket: "b", Prefix: "p/q", Endpoint: "https://h:1", Region: "eu-west-1", conn: &connection{}}) {
		t.Errorf("%+v %v", l, err)
	}
	if s := l.Join("sessions", "x").String(); s != "s3://b/p/q/sessions/x" {
		t.Error(s)
	}
	dir := "/a b/c%"
	if runtime.GOOS == "windows" {
		dir = `C:\a b\c%`
	}
	f, err := ParseLocation(FileURL(dir), "", "")
	if err != nil || f.Dir != dir {
		t.Errorf("%+v %v", f, err)
	}
	for _, bad := range []string{"", "x", "file://host/x", "file://rel", "s3://", "http://x/y"} {
		if _, err := ParseLocation(bad, "", ""); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := ParseLocation("s3://b", "h:1", ""); err == nil || !strings.Contains(err.Error(), "endpoint") {
		t.Errorf("bad endpoint: %v", err)
	}
}

func TestSecretNames(t *testing.T) {
	for name, want := range map[string]bool{
		".env": true, ".env.local": true, "a.pem": true, "id_rsa": true, "id_rsa.pub": false,
		".envrc": false, "env": false, "pem": false, "my.env": false, "id_ed25519": true, "id_ed25519_sk": true, "id_ecdsa": true,
		"id_ed25519.pub": false, "server.key": true, "key": false, "keyboard.ts": false, ".npmrc": true, ".netrc": true, ".pypirc": true,
		".env.example": false, ".env.sample": false, ".env.template": false, ".env.example.local": true,
	} {
		if isSecretName(name) != want {
			t.Errorf("%s: want %v", name, want)
		}
	}
}
