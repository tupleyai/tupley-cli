package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/filesystem"
)

// Kopia opens a repository from a config file that contains the storage
// options, which for S3 include the secret key. We do not want keys on disk, so
// we register our own storage type whose saved options are just a handle to a
// storage object that lives in this process.
const storageType = "tupley"

type storageHandle struct {
	ID string `json:"id"`
}

var openStorages sync.Map // handle ID -> blob.Storage

func init() {
	blob.AddSupportedStorage(storageType, storageHandle{},
		func(_ context.Context, h *storageHandle, _ bool) (blob.Storage, error) {
			st, ok := openStorages.Load(h.ID)
			if !ok {
				return nil, errors.New("storage is not open in this process")
			}
			return st.(blob.Storage), nil
		})
}

// storage adapts the blob backends to what Tupley needs.
type storage struct {
	blob.Storage
	id       string
	uploaded atomic.Int64
}

func openStorage(ctx context.Context, loc Location, cfg Config) (*storage, error) {
	var (
		st  blob.Storage
		err error
	)
	if loc.IsS3() {
		st, err = openS3(ctx, loc, cfg)
	} else {
		if cfg.ReadOnly {
			if _, err := os.Stat(loc.Dir); errors.Is(err, os.ErrNotExist) {
				return nil, ErrNoRepository
			}
		}
		st, err = filesystem.New(ctx, &filesystem.Options{Path: loc.Dir, FileMode: 0o600, DirectoryMode: 0o700}, !cfg.ReadOnly)
	}
	if err != nil {
		return nil, fmt.Errorf("open storage %s: %w", loc, err)
	}
	return &storage{Storage: st, id: loc.String()}, nil
}

// flush makes sure that everything written so far is stored.
func (s *storage) flush(ctx context.Context) error {
	if f, ok := s.Storage.(*s3Blobs); ok {
		return f.flush(ctx)
	}
	return nil
}

func (s *storage) ConnectionInfo() blob.ConnectionInfo {
	return blob.ConnectionInfo{Type: storageType, Config: &storageHandle{ID: s.id}}
}

func (s *storage) exists(ctx context.Context, id blob.ID) (bool, error) {
	found := false
	err := s.ListBlobs(ctx, id, func(m blob.Metadata) error {
		found = found || m.BlobID == id
		return nil
	})
	return found, err
}

// Kopia writes a marker blob per write session and deletes it on commit. The
// marker only protects unfinished uploads from a concurrent Kopia maintenance
// run, which Tupley never does. Skipping it saves three requests per checkpoint
// and lets saves work with credentials that cannot delete.
func isSessionMarker(id blob.ID) bool { return strings.HasPrefix(string(id), "s") }

func (s *storage) PutBlob(ctx context.Context, id blob.ID, data blob.Bytes, opts blob.PutOptions) error {
	if isSessionMarker(id) {
		if opts.GetModTime != nil {
			*opts.GetModTime = time.Now()
		}
		return nil
	}
	if err := s.Storage.PutBlob(ctx, id, data, opts); err != nil {
		return err
	}
	s.uploaded.Add(int64(data.Length()))
	return nil
}

func (s *storage) DeleteBlob(ctx context.Context, id blob.ID) error {
	if isSessionMarker(id) {
		return nil
	}
	return s.Storage.DeleteBlob(ctx, id)
}
