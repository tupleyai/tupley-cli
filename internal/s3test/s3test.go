// Package s3test is a small in-memory S3 server for tests. It implements what
// Tupley and Kopia use, and is deliberately strict: like a role with a session
// policy it answers 403 for missing keys, for deletes, and for anything outside
// the allowed prefix.
package s3test

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Bucket is the only bucket.
const Bucket = "test-bucket"

type object struct {
	data []byte
	etag string
	at   time.Time
}

// Server is a fake S3 endpoint.
type Server struct {
	*httptest.Server
	Prefix string // allowed prefix, may be empty

	// Broad answers 404 for missing keys, as S3 does when the credentials may
	// list the whole bucket. Set it before the first request.
	Broad bool
	// Refuse, if set, makes the server answer 403 to matching requests.
	Refuse func(method, key string) bool

	mu      sync.Mutex
	objects map[string]object
	deletes int
	log     []string
}

// New starts a server.
func New(prefix string) *Server {
	s := &Server{Prefix: prefix, objects: map[string]object{}}
	s.Server = httptest.NewServer(s)
	return s
}

// Deletes returns how many deletes were attempted.
func (s *Server) Deletes() int { s.mu.Lock(); defer s.mu.Unlock(); return s.deletes }

// TakeLog returns "METHOD key" for each request since the last call, with the
// prefix for a listing.
func (s *Server) TakeLog() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.log
	s.log = nil
	return l
}

// Objects returns a copy of all contents.
func (s *Server) Objects() map[string][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]byte{}
	for k, o := range s.objects {
		out[k] = o.data
	}
	return out
}

func fail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != Bucket || !strings.Contains(r.Header.Get("Authorization"), "Signature=") {
		fail(w, 403, "AccessDenied")
		return
	}
	if key == "" {
		s.log = append(s.log, "LIST "+r.URL.Query().Get("prefix"))
	} else {
		s.log = append(s.log, r.Method+" "+key)
	}
	if s.Refuse != nil && s.Refuse(r.Method, key) {
		fail(w, 403, "AccessDenied")
		return
	}
	if key == "" {
		if r.Method == "GET" && r.URL.Query().Get("list-type") == "2" {
			s.list(w, r)
			return
		}
		fail(w, 403, "AccessDenied")
		return
	}
	if !strings.HasPrefix(key, s.Prefix) {
		fail(w, 403, "AccessDenied")
		return
	}
	cur, exists := s.objects[key]
	switch r.Method {
	case "PUT":
		body, err := readBody(r)
		if err != nil {
			fail(w, 400, "InvalidRequest")
			return
		}
		if r.Header.Get("If-None-Match") == "*" && exists {
			fail(w, 412, "PreconditionFailed")
			return
		}
		if m := r.Header.Get("If-Match"); m != "" && (!exists || m != cur.etag) {
			fail(w, 412, "PreconditionFailed")
			return
		}
		sum := md5.Sum(body)
		o := object{body, `"` + hex.EncodeToString(sum[:]) + `"`, time.Now()}
		s.objects[key] = o
		w.Header().Set("ETag", o.etag)
	case "GET", "HEAD":
		if !exists && s.Broad {
			fail(w, 404, "NoSuchKey")
			return
		}
		if !exists {
			fail(w, 403, "AccessDenied")
			return
		}
		w.Header().Set("ETag", cur.etag)
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", cur.at, bytes.NewReader(cur.data))
	case "DELETE":
		s.deletes++
		fail(w, 403, "AccessDenied")
	default:
		fail(w, 405, "MethodNotAllowed")
	}
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix, delim := q.Get("prefix"), q.Get("delimiter")
	if !strings.HasPrefix(prefix, s.Prefix) {
		fail(w, 403, "AccessDenied")
		return
	}
	limit := 1000
	if n, err := strconv.Atoi(q.Get("max-keys")); err == nil && n > 0 {
		limit = min(n, limit)
	}
	type content struct {
		Key, ETag, LastModified string
		Size                    int
	}
	type common struct{ Prefix string }
	out := struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		Name, Prefix          string
		KeyCount              int
		IsTruncated           bool
		NextContinuationToken string `xml:",omitempty"`
		Contents              []content
		CommonPrefixes        []common
	}{Name: Bucket, Prefix: prefix}
	keys := make([]string, 0, len(s.objects))
	for k := range s.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	seen := map[string]bool{}
	after := q.Get("continuation-token")
	for _, k := range keys {
		if !strings.HasPrefix(k, prefix) || (after != "" && k <= after) {
			continue
		}
		if out.KeyCount == limit {
			out.IsTruncated = true
			break
		}
		if i := strings.Index(k[len(prefix):], delim); delim != "" && i >= 0 {
			p := k[:len(prefix)+i+len(delim)]
			out.NextContinuationToken = k
			if !seen[p] && !(after != "" && strings.HasPrefix(after, p)) {
				seen[p] = true
				out.CommonPrefixes = append(out.CommonPrefixes, common{p})
				out.KeyCount++
			}
			continue
		}
		o := s.objects[k]
		out.Contents = append(out.Contents, content{k, o.etag, o.at.UTC().Format("2006-01-02T15:04:05.000Z"), len(o.data)})
		out.NextContinuationToken = k
		out.KeyCount++
	}
	if !out.IsTruncated {
		out.NextContinuationToken = ""
	}
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(out)
}

// readBody undoes the aws-chunked encoding that S3 clients use over http.
func readBody(r *http.Request) ([]byte, error) {
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return io.ReadAll(r.Body)
	}
	var out bytes.Buffer
	br := bufio.NewReader(r.Body)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hexSize, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		n, err := strconv.ParseInt(hexSize, 16, 64)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return out.Bytes(), nil // trailers are not checked
		}
		if _, err := io.CopyN(&out, br, n); err != nil {
			return nil, err
		}
		if _, err := br.Discard(2); err != nil {
			return nil, err
		}
	}
}
