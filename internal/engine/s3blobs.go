package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmw "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/kopia/kopia/repo/blob"
	"golang.org/x/sync/singleflight"

	"github.com/tupleyai/tupley-cli/internal/retryfs"
)

// s3Blobs is Kopia's blob storage on S3. The objects are the same as those of
// Kopia's own S3 backend; what differs is how few requests it needs:
//
//   - The listings Kopia asks for (index blobs, format blobs) are answered from
//     a catalogue. Only one writer adds to a repository, so when the caller knows
//     that nobody else has written since (Config.Trusted) the catalogue on disk is
//     complete and nothing is listed. Otherwise it is listed once, at Open.
//   - Index and metadata blobs stay on disk once written or read. They are
//     immutable and encrypted.
//   - Uploads run in the background and in parallel. An index blob is sent only
//     after everything before it has arrived, so the bucket never holds an index
//     that points at missing data. flush waits for all of them.
//   - Reading any part of a blob fetches all of it, so a restore does not send a
//     request per file.
type s3Blobs struct {
	blob.DefaultProviderImplementation
	cli    *s3.Client
	loc    Location
	prefix string // ends with "/"
	dir    string // local copies

	fetches singleflight.Group

	mu       sync.Mutex
	known    map[blob.ID]blob.Metadata // the catalogue
	data     []blob.ID                 // cached data blobs, oldest first
	dataSize int64

	slots   chan struct{}
	uploads []*transfer
}

type transfer struct {
	id   blob.ID
	done chan struct{}
	err  error
}

const (
	catalogueFile = "catalogue.json"
	// Data blobs are kept only while the engine is open.
	maxDataCache     = 512 << 20
	maxMetadataCache = 256 << 20
	parallelUploads  = 4
	parallelFetches  = 32
)

// Kopia's format blobs. There are no others in a repository we created.
var formatBlobs = []blob.ID{"kopia.repository", "kopia.blobcfg"}

func isIndex(id blob.ID) bool { return id[0] == 'x' }

// isCatalogued reports whether the catalogue knows every blob with this ID or
// prefix.
func isCatalogued(id blob.ID) bool { return isIndex(id) || strings.HasPrefix(string(id), "kopia.") }

// isData reports whether a blob holds file contents, as opposed to directories,
// snapshot records, indexes and formats.
func isData(id blob.ID) bool { return id[0] == 'p' }

func openS3(ctx context.Context, loc Location, cfg Config) (*s3Blobs, error) {
	cli, err := loc.S3Client(ctx)
	if err != nil {
		return nil, err
	}
	s := &s3Blobs{
		cli: cli, loc: loc, prefix: loc.Prefix + "/", dir: filepath.Join(cfg.CacheDir, "blobs"),
		known: map[blob.ID]blob.Metadata{}, slots: make(chan struct{}, parallelUploads),
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	if cfg.New {
		return s, nil
	}
	if cfg.Trusted {
		if b, err := os.ReadFile(filepath.Join(s.dir, catalogueFile)); err == nil && json.Unmarshal(b, &s.known) == nil && len(s.known) > 0 {
			return s, nil
		}
		s.known = map[blob.ID]blob.Metadata{}
	}
	return s, s.list(ctx)
}

// list fills the catalogue from the bucket and fetches the blobs that opening
// the repository needs, in parallel.
func (s *s3Blobs) list(ctx context.Context) error {
	var wg sync.WaitGroup
	errs := make([]error, len(formatBlobs)+1)
	for i, id := range formatBlobs {
		wg.Go(func() {
			// Fetch right away instead of listing first.
			err := s.fetch(ctx, id)
			if errors.Is(err, blob.ErrBlobNotFound) {
				return
			}
			if isDenied(err) {
				// Credentials that can list only one prefix, like those of Tupley
				// Cloud, get 403 instead of 404 for a missing key. Listing tells
				// whether it is missing or really denied.
				var found bool
				lerr := s.listRemote(ctx, id, func(m blob.Metadata) error { found = found || m.BlobID == id; return nil })
				if lerr == nil && !found {
					return
				}
			}
			if err != nil {
				errs[i] = err
				return
			}
			st, err := os.Stat(s.path(id))
			if err != nil {
				errs[i] = err
				return
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			s.known[id] = blob.Metadata{BlobID: id, Length: st.Size(), Timestamp: st.ModTime().UTC()}
		})
	}
	slots := make(chan struct{}, parallelFetches)
	wg.Go(func() {
		errs[len(formatBlobs)] = s.listRemote(ctx, "x", func(m blob.Metadata) error {
			s.mu.Lock()
			s.known[m.BlobID] = m
			s.mu.Unlock()
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				_ = s.fetch(ctx, m.BlobID) // GetBlob tries again and reports it
			})
			return nil
		})
	})
	wg.Wait()
	return errors.Join(errs...)
}

func isDenied(err error) bool {
	var ae smithy.APIError
	return errors.As(err, &ae) && (ae.ErrorCode() == "AccessDenied" || ae.ErrorCode() == "Forbidden")
}

func (s *s3Blobs) listRemote(ctx context.Context, prefix blob.ID, cb func(blob.Metadata) error) error {
	pages := s3.NewListObjectsV2Paginator(s.cli, &s3.ListObjectsV2Input{
		Bucket: &s.loc.Bucket, Prefix: aws.String(s.prefix + string(prefix)),
	})
	for pages.HasMorePages() {
		p, err := pages.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("list %s: %w", s.loc, err)
		}
		for _, o := range p.Contents {
			id := strings.TrimPrefix(aws.ToString(o.Key), s.prefix)
			if id == ".storageconfig" { // Kopia's own S3 backend may leave one
				continue
			}
			if err := cb(blob.Metadata{BlobID: blob.ID(id), Length: aws.ToInt64(o.Size), Timestamp: aws.ToTime(o.LastModified)}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *s3Blobs) lookup(id blob.ID) (blob.Metadata, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.known[id]
	return m, ok
}

// ListBlobs implements blob.Storage.
func (s *s3Blobs) ListBlobs(ctx context.Context, prefix blob.ID, cb func(blob.Metadata) error) error {
	if prefix == "" || !isCatalogued(prefix) {
		if err := s.wait(ctx); err != nil {
			return err
		}
		return s.listRemote(ctx, prefix, cb)
	}
	s.mu.Lock()
	var found []blob.Metadata
	for id, m := range s.known {
		if strings.HasPrefix(string(id), string(prefix)) {
			found = append(found, m)
		}
	}
	s.mu.Unlock()
	sort.Slice(found, func(i, j int) bool { return found[i].BlobID < found[j].BlobID })
	for _, m := range found {
		if err := cb(m); err != nil {
			return err
		}
	}
	return nil
}

func (s *s3Blobs) path(id blob.ID) string { return filepath.Join(s.dir, string(id)) }

// GetBlob implements blob.Storage.
func (s *s3Blobs) GetBlob(ctx context.Context, id blob.ID, offset, length int64, out blob.OutputBuffer) error {
	out.Reset()
	meta, ok := s.lookup(id)
	if isCatalogued(id) && !ok {
		return blob.ErrBlobNotFound
	}
	for attempt := 0; ; attempt++ {
		f, err := os.Open(s.path(id))
		if errors.Is(err, os.ErrNotExist) && attempt < 3 { // not cached, or evicted just now
			if err := s.fetch(ctx, id); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		if ok && st.Size() != meta.Length && attempt < 3 { // damaged copy
			os.Remove(s.path(id))
			continue
		}
		if length < 0 {
			offset, length = 0, st.Size()
		}
		if offset < 0 || offset+length > st.Size() {
			return blob.ErrInvalidRange
		}
		_, err = io.Copy(out, io.NewSectionReader(f, offset, length))
		return err
	}
}

// fetch downloads a whole blob into the local cache unless it is there.
func (s *s3Blobs) fetch(ctx context.Context, id blob.ID) error {
	if _, err := os.Stat(s.path(id)); err == nil {
		return nil
	}
	_, err, _ := s.fetches.Do(string(id), func() (any, error) {
		if _, err := os.Stat(s.path(id)); err == nil {
			return nil, nil
		}
		o, err := s.cli.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.loc.Bucket, Key: aws.String(s.prefix + string(id))})
		if err != nil {
			return nil, s.translate("read", id, err)
		}
		defer o.Body.Close()
		return nil, s.keep(id, o.Body, aws.ToInt64(o.ContentLength))
	})
	return err
}

// keep stores a blob in the local cache.
func (s *s3Blobs) keep(id blob.ID, r io.Reader, size int64) error {
	tmp, err := os.CreateTemp(s.dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, r)
	if err == nil && n != size {
		err = io.ErrUnexpectedEOF
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return fmt.Errorf("cache %s: %w", id, err)
	}
	if err := retryfs.Rename(tmp.Name(), s.path(id)); err != nil {
		return err
	}
	if isData(id) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.data, s.dataSize = append(s.data, id), s.dataSize+size
		for s.dataSize > maxDataCache && len(s.data) > 1 {
			if st, err := os.Stat(s.path(s.data[0])); err == nil {
				s.dataSize -= st.Size()
			}
			os.Remove(s.path(s.data[0]))
			s.data = s.data[1:]
		}
	}
	return nil
}

// translate turns an S3 error into the one Kopia expects.
func (s *s3Blobs) translate(verb string, id blob.ID, err error) error {
	var ae smithy.APIError
	if errors.As(err, &ae) && (ae.ErrorCode() == "NoSuchKey" || ae.ErrorCode() == "NotFound") {
		return blob.ErrBlobNotFound
	}
	return fmt.Errorf("%s %s/%s: %w", verb, s.loc, id, err)
}

// GetMetadata implements blob.Storage.
func (s *s3Blobs) GetMetadata(ctx context.Context, id blob.ID) (blob.Metadata, error) {
	if isCatalogued(id) {
		if m, ok := s.lookup(id); ok {
			return m, nil
		}
		return blob.Metadata{}, blob.ErrBlobNotFound
	}
	if err := s.wait(ctx); err != nil {
		return blob.Metadata{}, err
	}
	o, err := s.cli.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.loc.Bucket, Key: aws.String(s.prefix + string(id))})
	if err != nil {
		return blob.Metadata{}, s.translate("read", id, err)
	}
	return blob.Metadata{BlobID: id, Length: aws.ToInt64(o.ContentLength), Timestamp: aws.ToTime(o.LastModified)}, nil
}

// PutBlob implements blob.Storage. It returns before the blob has arrived; wait
// reports whether it did.
func (s *s3Blobs) PutBlob(ctx context.Context, id blob.ID, data blob.Bytes, opts blob.PutOptions) error {
	if opts.DoNotRecreate || opts.HasRetentionOptions() {
		return blob.ErrUnsupportedPutBlobOption
	}
	if !opts.SetModTime.IsZero() {
		return blob.ErrSetTimeUnsupported
	}
	// Kopia reuses the buffer once we return.
	var buf bytes.Buffer
	buf.Grow(data.Length())
	if _, err := data.WriteTo(&buf); err != nil {
		return err
	}
	if !isData(id) {
		if err := s.keep(id, bytes.NewReader(buf.Bytes()), int64(buf.Len())); err != nil {
			return err
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	if opts.GetModTime != nil {
		*opts.GetModTime = now
	}

	select {
	case s.slots <- struct{}{}: // bounds the memory held by copies
	case <-ctx.Done():
		return ctx.Err()
	}
	up := &transfer{id: id, done: make(chan struct{})}
	s.mu.Lock()
	var before []*transfer
	if isIndex(id) {
		before = append(before, s.uploads...)
	}
	s.uploads = append(s.uploads, up)
	if isCatalogued(id) {
		s.known[id] = blob.Metadata{BlobID: id, Length: int64(buf.Len()), Timestamp: now}
	}
	s.mu.Unlock()

	// The upload outlives Kopia's write session, whose context ends with it, but
	// not a cancelled command: the caller's flush passes on the cancellation.
	uctx := context.WithoutCancel(ctx)
	go func() {
		defer close(up.done)
		defer func() { <-s.slots }()
		for _, b := range before {
			if <-b.done; b.err != nil {
				up.err = fmt.Errorf("%s was not sent: %w", id, b.err)
				return
			}
		}
		o, err := s.cli.PutObject(uctx, &s3.PutObjectInput{
			Bucket: &s.loc.Bucket, Key: aws.String(s.prefix + string(id)),
			Body: bytes.NewReader(buf.Bytes()), ContentType: aws.String("application/x-kopia"),
		})
		if err != nil {
			up.err = s.translate("write", id, err)
			return
		}
		if t, ok := awsmw.GetServerTime(o.ResultMetadata); ok && isCatalogued(id) {
			s.mu.Lock()
			s.known[id] = blob.Metadata{BlobID: id, Length: int64(buf.Len()), Timestamp: t.UTC()}
			s.mu.Unlock()
		}
	}()
	return nil
}

// wait blocks until the uploads started so far have arrived.
func (s *s3Blobs) wait(ctx context.Context) error {
	s.mu.Lock()
	pending := append([]*transfer(nil), s.uploads...)
	s.mu.Unlock()
	var errs []error
	for _, u := range pending {
		select {
		case <-u.done:
			errs = append(errs, u.err)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return errors.Join(errs...)
}

// flush waits for all uploads and stores the catalogue for the next process.
func (s *s3Blobs) flush(ctx context.Context) error {
	if err := s.wait(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	s.uploads = nil
	b, err := json.Marshal(s.known)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return retryfs.Rename(tmp.Name(), filepath.Join(s.dir, catalogueFile))
}

// DeleteBlob implements blob.Storage. Tupley never runs Kopia's maintenance,
// the only thing that deletes.
func (s *s3Blobs) DeleteBlob(context.Context, blob.ID) error {
	return errors.New("deleting is not supported")
}

// Close implements blob.Storage. It trims the local cache.
func (s *s3Blobs) Close(context.Context) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil
	}
	type file struct {
		path string
		size int64
		at   time.Time
	}
	var meta []file
	var total int64
	for _, e := range entries {
		p := filepath.Join(s.dir, e.Name())
		if isData(blob.ID(e.Name())) {
			os.Remove(p)
			continue
		}
		if st, err := e.Info(); err == nil && e.Name()[0] == 'q' {
			meta = append(meta, file{p, st.Size(), st.ModTime()})
			total += st.Size()
		}
	}
	sort.Slice(meta, func(i, j int) bool { return meta[i].at.Before(meta[j].at) })
	for _, f := range meta {
		if total <= maxMetadataCache {
			break
		}
		os.Remove(f.path)
		total -= f.size
	}
	return nil
}

// ConnectionInfo implements blob.Storage; the wrapper overrides it.
func (s *s3Blobs) ConnectionInfo() blob.ConnectionInfo { return blob.ConnectionInfo{Type: storageType} }

// DisplayName implements blob.Storage.
func (s *s3Blobs) DisplayName() string { return s.loc.String() }
