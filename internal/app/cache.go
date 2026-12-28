package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

// knownHead is what this machine remembers about the head of a session, so that
// the next save does not have to read it. It is only a guess: the conditional
// write of the next head decides whether it was right.
type knownHead struct {
	Hash    string     `json:"hash"`    // of head.json; "" means there is no step yet
	Version string     `json:"version"` // storage version (ETag) of head.json
	Head    meta.Head  `json:"head"`
	Step    *meta.Step `json:"step"` // the head's step record; nil without a step
}

// cacheDir returns the local cache of a session. It holds copies of encrypted
// blobs and of step records, and may be deleted at any time.
func (a *App) cacheDir(s *session) string {
	h := sha256.Sum256([]byte(s.loc.Endpoint + " " + s.loc.String()))
	return filepath.Join(config.Dir(a.Home), "cache", s.id+"-"+hex.EncodeToString(h[:4]))
}

func (a *App) headFile(s *session) string { return filepath.Join(a.cacheDir(s), "head.json") }

func (a *App) loadKnownHead(s *session) (k knownHead, ok bool) {
	b, err := os.ReadFile(a.headFile(s))
	return k, err == nil && json.Unmarshal(b, &k) == nil && (k.Hash == "") == (k.Step == nil)
}

// rememberHead stores k. Failing to only makes the next save slower.
func (a *App) rememberHead(s *session, k knownHead) {
	b, err := json.Marshal(k)
	if err != nil || os.MkdirAll(a.cacheDir(s), 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(a.cacheDir(s), ".tmp-*")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if errors.Join(err, tmp.Close()) == nil {
		_ = os.Rename(tmp.Name(), a.headFile(s))
	}
}

// upToDate reports whether the local cache belongs to the given head, which was
// just read from the storage.
func (a *App) upToDate(s *session, now knownHead) bool {
	k, ok := a.loadKnownHead(s)
	return ok && k.Hash != "" && k.Hash == now.Hash
}
