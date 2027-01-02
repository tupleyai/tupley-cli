// Package meta keeps the session record, the step records and the head pointer
// that decides which step counts as saved.
package meta

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/flock"
	"github.com/tupleyai/tupley-cli/internal/retryfs"
)

// ErrNotFound means the object does not exist.
var ErrNotFound = errors.New("not found")

// ErrConflict means the object changed since it was read.
var ErrConflict = errors.New("changed by another writer")

// Store is a small object store with compare-and-swap writes. A version is an
// opaque string; "" stands for "does not exist".
type Store interface {
	Get(ctx context.Context, key string) (data []byte, version string, err error)
	// PutIf writes only if the current version is ifVersion, else ErrConflict.
	PutIf(ctx context.Context, key string, data []byte, ifVersion string) (version string, err error)
	// List returns the names of the entries directly below dir, sorted.
	List(ctx context.Context, dir string) ([]string, error)
}

// OpenStore returns a store for the location.
func OpenStore(ctx context.Context, loc engine.Location) (Store, error) {
	if !loc.IsS3() {
		return fileStore{loc.Dir}, nil
	}
	cli, err := loc.S3Client(ctx)
	if err != nil {
		return nil, err
	}
	return &s3Store{cli, loc.Bucket, loc.Prefix}, nil
}

type fileStore struct{ dir string }

func (s fileStore) path(key string) string { return filepath.Join(s.dir, filepath.FromSlash(key)) }

func contentVersion(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (s fileStore) Get(_ context.Context, key string) ([]byte, string, error) {
	b, err := retryfs.ReadFile(s.path(key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	return b, contentVersion(b), nil
}

func (s fileStore) PutIf(ctx context.Context, key string, data []byte, ifVersion string) (string, error) {
	p := s.path(key)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	// The kernel drops the lock if this process dies.
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(p), ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := flock.Lock(lock); err != nil {
		return "", fmt.Errorf("lock %s: %w", filepath.Dir(p), err)
	}
	_, current, err := s.Get(ctx, key)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", err
	}
	if current != ifVersion {
		return "", ErrConflict
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return "", err
	}
	return contentVersion(data), retryfs.Rename(tmp.Name(), p)
}

func (s fileStore) List(_ context.Context, dir string) ([]string, error) {
	entries, err := os.ReadDir(s.path(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

type s3Store struct {
	cli    *s3.Client
	bucket string
	prefix string
}

func errorCode(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func (s *s3Store) Get(ctx context.Context, key string) ([]byte, string, error) {
	full := path.Join(s.prefix, key)
	out, err := s.cli.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &full})
	if code := errorCode(err); code == "AccessDenied" || code == "Forbidden" {
		// Credentials whose ListBucket is limited to a prefix get 403, not 404,
		// for a missing key. A listing tells the two apart.
		l, lerr := s.cli.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &full, MaxKeys: aws.Int32(1)})
		if lerr == nil {
			if len(l.Contents) == 0 || aws.ToString(l.Contents[0].Key) != full {
				return nil, "", ErrNotFound
			}
			// It exists: either it was created just now, or reading is denied.
			out, err = s.cli.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &full})
		}
	}
	if code := errorCode(err); code == "NoSuchKey" || code == "NotFound" {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", fmt.Errorf("read s3://%s/%s: %w", s.bucket, full, err)
	}
	defer out.Body.Close()
	b, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read s3://%s/%s: %w", s.bucket, full, err)
	}
	return b, aws.ToString(out.ETag), nil
}

func (s *s3Store) PutIf(ctx context.Context, key string, data []byte, ifVersion string) (string, error) {
	full := path.Join(s.prefix, key)
	in := &s3.PutObjectInput{
		Bucket: &s.bucket, Key: &full, Body: bytes.NewReader(data), ContentType: aws.String("application/json"),
	}
	if ifVersion == "" {
		in.IfNoneMatch = aws.String("*")
	} else {
		in.IfMatch = &ifVersion
	}
	out, err := s.cli.PutObject(ctx, in)
	if err == nil {
		return aws.ToString(out.ETag), nil
	}
	switch errorCode(err) {
	case "PreconditionFailed", "ConditionalRequestConflict", "NoSuchKey":
		// The SDK retries lost responses, so a failed condition can be caused by
		// our own first attempt. The content tells.
		if cur, v, gerr := s.Get(ctx, key); gerr == nil && bytes.Equal(cur, data) {
			return v, nil
		}
		return "", ErrConflict
	}
	return "", fmt.Errorf("write s3://%s/%s: %w", s.bucket, full, err)
}

func (s *s3Store) List(ctx context.Context, dir string) ([]string, error) {
	prefix := path.Join(s.prefix, dir) + "/"
	var out []string
	pages := s3.NewListObjectsV2Paginator(s.cli, &s3.ListObjectsV2Input{
		Bucket: &s.bucket, Prefix: &prefix, Delimiter: aws.String("/"),
	})
	for pages.HasMorePages() {
		p, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list s3://%s/%s: %w", s.bucket, prefix, err)
		}
		for _, c := range p.Contents {
			out = append(out, strings.TrimPrefix(aws.ToString(c.Key), prefix))
		}
		for _, c := range p.CommonPrefixes {
			out = append(out, strings.TrimSuffix(strings.TrimPrefix(aws.ToString(c.Prefix), prefix), "/"))
		}
	}
	sort.Strings(out)
	return out, nil
}
