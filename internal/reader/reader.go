// Package reader answers questions about one saved step (docs/SPEC-0.2.md, 3.5):
// its files, its changes and its conversation. It only reads. Nothing in this
// package may log a password, a file path, file contents or message text.
package reader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

// Request is the event the API sends.
type Request struct {
	Op           string `json:"op"`
	Bucket       string `json:"bucket"`
	Prefix       string `json:"prefix"`
	Region       string `json:"region"`
	RepoPassword string `json:"repoPassword"`
	Step         int    `json:"step"`
	Path         string `json:"path"`
	FromStep     *int   `json:"fromStep"`
	MaxBytes     int64  `json:"maxBytes"`
}

// Error codes.
const (
	CodeNotFound   = "not_found"
	CodeTooLarge   = "too_large"
	CodeBadRequest = "bad_request"
	CodeInternal   = "internal"
)

// Error is an answer the caller may show. Its message never goes to the log.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func errorf(code, format string, args ...any) error {
	return &Error{code, fmt.Sprintf(format, args...)}
}

const (
	// maxResponse bounds the encoded answer. Lambda allows 6 MB, and the API
	// wraps the answer once more.
	maxResponse  = 4_000_000
	maxBody      = maxResponse - 100_000 // leaves room for what surrounds the text
	maxSessions  = 8
	maxDisk      = 256 << 20
	maxBlockRAM  = 128 << 20
	defaultBytes = 1 << 20
)

// Service answers requests. It keeps repositories open between them.
type Service struct {
	dir     string
	log     *log.Logger
	blocks  *engine.BlockCache
	maxDisk int64
	// locate finds the session. Tests replace it to use directories.
	locate func(Request) (engine.Location, error)

	mu       sync.Mutex // one request at a time, as in Lambda
	sessions []*session // least recently used first
	buckets  map[string]engine.Location
}

// New returns a service that uses cacheDir, which it empties first.
func New(cacheDir string, l *log.Logger) (*Service, error) {
	// A crashed process may have left files behind.
	if err := os.RemoveAll(cacheDir); err != nil {
		return nil, err
	}
	s := &Service{
		dir: cacheDir, log: l, blocks: engine.NewBlockCache(maxBlockRAM), maxDisk: maxDisk,
		buckets: map[string]engine.Location{},
	}
	s.locate = s.bucket
	return s, os.MkdirAll(cacheDir, 0o700)
}

var (
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	prefixName = regexp.MustCompile(`^[A-Za-z0-9_-]+(/[A-Za-z0-9_-]+)*$`)
	regionName = regexp.MustCompile(`^[a-z0-9-]*$`)
)

// bucket returns the location of a session. Sessions in one bucket share a client.
func (s *Service) bucket(r Request) (engine.Location, error) {
	prefix := strings.TrimSuffix(r.Prefix, "/")
	if !bucketName.MatchString(r.Bucket) || !prefixName.MatchString(prefix) || !regionName.MatchString(r.Region) {
		return engine.Location{}, errorf(CodeBadRequest, "bucket, prefix or region is missing or not valid")
	}
	key := r.Region + "/" + r.Bucket
	loc, ok := s.buckets[key]
	if !ok {
		var err error
		if loc, err = engine.ParseLocation("s3://"+r.Bucket, "", r.Region); err != nil {
			return loc, err
		}
		s.buckets[key] = loc
	}
	return loc.Join(prefix), nil
}

// Handle answers one event. The result is always a JSON object, with an "error"
// member if the request failed.
func (s *Service) Handle(ctx context.Context, event []byte) []byte {
	start := time.Now()
	var req Request
	var out any
	var err error
	if json.Unmarshal(event, &req) != nil {
		err = errorf(CodeBadRequest, "the event is not valid")
	} else {
		out, err = s.Do(ctx, req)
	}
	var body []byte
	if err == nil {
		if body, err = encode(out); err == nil && len(body) > maxResponse {
			err = errorf(CodeTooLarge, "the answer is larger than %d bytes", maxResponse)
		}
	}
	code := "ok"
	if err != nil {
		e, cause := public(err)
		code = e.Code
		if e.Code == CodeInternal {
			s.log.Printf("internal error: %v", cause)
		}
		body, _ = encode(map[string]*Error{"error": e})
	}
	op := req.Op
	if !slices.Contains([]string{"tree", "file", "diff", "conversation"}, op) {
		op = "invalid"
	}
	s.log.Printf("op=%s step=%d result=%s bytes=%d ms=%d", op, req.Step, code, len(body), time.Since(start).Milliseconds())
	return body
}

// public turns any error into one that can be shown, and says what to log.
func public(err error) (*Error, error) {
	var e *Error
	switch {
	case errors.As(err, &e):
		return e, nil
	case errors.Is(err, engine.ErrPathNotFound):
		return &Error{CodeNotFound, "there is no such path at this step"}, nil
	case errors.Is(err, engine.ErrNotDirectory):
		return &Error{CodeBadRequest, "the path is not a directory"}, nil
	case errors.Is(err, engine.ErrNotFile):
		return &Error{CodeBadRequest, "the path is not a file"}, nil
	case errors.Is(err, engine.ErrNoRepository):
		return &Error{CodeNotFound, "the session has no saved steps"}, nil
	case errors.Is(err, context.DeadlineExceeded):
		return &Error{CodeInternal, "reading this step took too long"}, err
	}
	return &Error{CodeInternal, "this step could not be read"}, err
}

func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // source code is full of < and &
	err := enc.Encode(v)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), err
}

// jsonSize returns the encoded size of a string.
func jsonSize(s string) int {
	n := len(s) + 2
	for i := range len(s) {
		switch c := s[i]; {
		case c == '"', c == '\\', c == '\n', c == '\t', c == '\r', c == '\b', c == '\f':
			n++
		case c < 0x20:
			n += 5
		}
	}
	// U+2028 and U+2029 become six bytes instead of three.
	return n + 3*(strings.Count(s, "\u2028")+strings.Count(s, "\u2029"))
}

// Do answers one request.
func (s *Service) Do(ctx context.Context, r Request) (any, error) {
	var op func(context.Context, *session, Request, meta.Step) (any, error)
	switch r.Op {
	case "tree":
		op = tree
	case "file":
		op = file
	case "diff":
		op = diff
	case "conversation":
		op = conversation
	default:
		return nil, errorf(CodeBadRequest, "op must be tree, file, diff or conversation")
	}
	if r.Step < 1 {
		return nil, errorf(CodeBadRequest, "step must be 1 or more")
	}
	if r.MaxBytes < 0 {
		return nil, errorf(CodeBadRequest, "maxBytes must not be negative")
	}
	if r.RepoPassword == "" {
		return nil, errorf(CodeBadRequest, "repoPassword is missing")
	}
	var err error
	if r.Path, err = cleanPath(r.Path); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	ses, err := s.session(ctx, r)
	if err != nil {
		return nil, err
	}
	defer func() { s.trim(context.WithoutCancel(ctx)) }()

	// Opening the repository and reading the records are separate round trips.
	var wg sync.WaitGroup
	var openErr error
	if ses.rd == nil {
		wg.Go(func() { openErr = ses.open(ctx) })
	}
	rec, err := ses.step(ctx, r.Step)
	wg.Wait()
	if err == nil {
		err = openErr
	}
	var out any
	if err == nil {
		out, err = op(ctx, ses, r, rec)
	}
	if errors.Is(err, engine.ErrNoSnapshot) {
		// Saved after the repository was opened.
		if err = ses.open(ctx); err == nil {
			out, err = op(ctx, ses, r, rec)
		}
	}
	if err != nil {
		if e, _ := public(err); e.Code == CodeInternal || ses.rd == nil {
			s.drop(context.WithoutCancel(ctx), ses) // do not trust what is cached
		}
		return nil, err
	}
	return out, nil
}

// cleanPath accepts a slash path relative to the workspace.
func cleanPath(p string) (string, error) {
	var parts []string
	for part := range strings.SplitSeq(p, "/") {
		switch {
		case part == "" || part == ".":
		case part == ".." || strings.ContainsRune(part, 0):
			return "", errorf(CodeBadRequest, "the path is not valid")
		default:
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "/"), nil
}

// session is one repository with its step records.
type session struct {
	key    string
	dir    string
	loc    engine.Location
	pass   string
	blocks *engine.BlockCache
	store  meta.Store
	rd     *engine.Reader
	head   int
	steps  map[int]meta.Step
}

// session finds or adds the session of a request. The password is part of the
// key, so a cached session never opens with another one.
func (s *Service) session(ctx context.Context, r Request) (*session, error) {
	loc, err := s.locate(r)
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256([]byte(r.Region + "\x00" + loc.String() + "\x00" + r.RepoPassword))
	key := hex.EncodeToString(h[:])
	if i := slices.IndexFunc(s.sessions, func(x *session) bool { return x.key == key }); i >= 0 {
		ses := s.sessions[i]
		s.sessions = append(slices.Delete(s.sessions, i, i+1), ses)
		return ses, nil
	}
	store, err := meta.OpenStore(ctx, loc.Join("meta"))
	if err != nil {
		return nil, err
	}
	ses := &session{
		key: key, dir: filepath.Join(s.dir, key[:32]), loc: loc, pass: r.RepoPassword,
		blocks: s.blocks, store: store, steps: map[int]meta.Step{},
	}
	s.sessions = append(s.sessions, ses)
	return ses, nil
}

// open opens the repository, again if it is open already. Index blobs that are
// on disk are not fetched again.
func (s *session) open(ctx context.Context) error {
	if s.rd != nil {
		_ = s.rd.Close(context.WithoutCancel(ctx))
		s.rd = nil
	}
	rd, err := engine.OpenReader(ctx, s.loc.Join("repo"), s.pass, engine.ReaderConfig{CacheDir: s.dir, Blocks: s.blocks})
	if err == nil {
		s.rd = rd
	}
	return err
}

// step reads a step record. Only steps up to the head count as saved.
func (s *session) step(ctx context.Context, n int) (meta.Step, error) {
	if rec, ok := s.steps[n]; ok {
		return rec, nil
	}
	if n > s.head {
		if err := s.readHead(ctx); err != nil {
			return meta.Step{}, err
		}
	}
	if n > s.head {
		return meta.Step{}, errorf(CodeNotFound, "the session has steps 1 to %d", s.head)
	}
	b, _, err := s.store.Get(ctx, fmt.Sprintf("steps/%06d.json", n))
	if errors.Is(err, meta.ErrNotFound) {
		return meta.Step{}, errorf(CodeNotFound, "step %d is not stored any more", n)
	}
	if err != nil {
		return meta.Step{}, err
	}
	var rec meta.Step
	if json.Unmarshal(b, &rec) != nil || rec.Step != n {
		return meta.Step{}, errors.New("a step record is damaged")
	}
	s.steps[n] = rec // a record never changes
	return rec, nil
}

func (s *session) readHead(ctx context.Context) error {
	b, _, err := s.store.Get(ctx, "head.json")
	if errors.Is(err, meta.ErrNotFound) {
		return errorf(CodeNotFound, "the session has no saved steps")
	}
	if err != nil {
		return err
	}
	var h meta.Head
	if json.Unmarshal(b, &h) != nil {
		return errors.New("head.json is damaged")
	}
	s.head = h.Step
	return nil
}

func (s *Service) drop(ctx context.Context, ses *session) {
	if ses.rd != nil {
		_ = ses.rd.Close(ctx)
		ses.rd = nil
	}
	_ = os.RemoveAll(ses.dir)
	s.sessions = slices.DeleteFunc(s.sessions, func(x *session) bool { return x == ses })
}

// trim keeps the number of open sessions and their disk space within bounds. A
// session that is too large alone goes too.
func (s *Service) trim(ctx context.Context) {
	for len(s.sessions) > 0 && (len(s.sessions) > maxSessions || diskUse(s.dir) > s.maxDisk) {
		s.drop(ctx, s.sessions[0])
	}
}

func diskUse(dir string) (total int64) {
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if st, err := d.Info(); err == nil {
				total += st.Size()
			}
		}
		return nil
	})
	return total
}
