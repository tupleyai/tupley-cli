package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Location is a directory or a bucket prefix.
type Location struct {
	Dir string // set for file:// locations

	Bucket   string // set for s3:// locations
	Prefix   string // no leading or trailing slash
	Endpoint string // optional, e.g. https://<account>.r2.cloudflarestorage.com
	Region   string

	// Credentials for S3. When nil, the standard AWS chain is used.
	Credentials aws.CredentialsProvider

	conn *connection
}

// ParseLocation parses file:///abs/path or s3://bucket/prefix. An absolute path of
// this system is a directory too: on Windows that is C:\dir, which is no URL.
func ParseLocation(raw, endpoint, region string) (Location, error) {
	if filepath.IsAbs(raw) {
		return Location{Dir: filepath.Clean(raw)}, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return Location{}, fmt.Errorf("invalid location %q: %w", raw, err)
	}
	switch u.Scheme {
	case "file":
		dir := u.Path
		if filepath.Separator != '/' && filepath.VolumeName(strings.TrimPrefix(dir, "/")) != "" {
			dir = dir[1:] // file:///C:/dir
		}
		if dir = filepath.FromSlash(dir); u.Host != "" || !filepath.IsAbs(dir) {
			return Location{}, fmt.Errorf("invalid location %q: want file:///absolute/path", raw)
		}
		return Location{Dir: filepath.Clean(dir)}, nil
	case "s3":
		if u.Host == "" {
			return Location{}, fmt.Errorf("invalid location %q: want s3://bucket/prefix", raw)
		}
		if endpoint != "" {
			e, err := url.Parse(endpoint)
			if err != nil || (e.Scheme != "https" && e.Scheme != "http") || e.Host == "" || strings.Trim(e.Path, "/") != "" {
				return Location{}, fmt.Errorf("invalid endpoint %q: want https://host[:port]", endpoint)
			}
		}
		return Location{Bucket: u.Host, Prefix: strings.Trim(u.Path, "/"), Endpoint: endpoint, Region: region, conn: &connection{}}, nil
	}
	return Location{}, fmt.Errorf("invalid location %q: want file:///path or s3://bucket/prefix", raw)
}

// FileURL returns the file:// form of an absolute path. A Windows path gets the
// slash a URL needs before the drive: file:///C:/dir.
func FileURL(dir string) string {
	p := filepath.ToSlash(dir)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

// IsS3 reports whether the location is a bucket.
func (l Location) IsS3() bool { return l.Bucket != "" }

func (l Location) String() string {
	if l.IsS3() {
		return "s3://" + path.Join(l.Bucket, l.Prefix)
	}
	return FileURL(l.Dir)
}

// Join returns a location below l.
func (l Location) Join(elem ...string) Location {
	if l.IsS3() {
		l.Prefix = path.Join(append([]string{l.Prefix}, elem...)...)
	} else {
		l.Dir = filepath.Join(append([]string{l.Dir}, elem...)...)
	}
	return l
}

// connection creates the AWS client of a location once per process, so that the
// metadata and the snapshots share credentials and connections.
type connection struct {
	once sync.Once
	cli  *s3.Client
	err  error
}

// S3Client returns the client for this location.
func (l Location) S3Client(ctx context.Context) (*s3.Client, error) {
	if l.conn == nil {
		return l.newClient(ctx)
	}
	l.conn.once.Do(func() { l.conn.cli, l.conn.err = l.newClient(ctx) })
	return l.conn.cli, l.conn.err
}

func (l Location) newClient(ctx context.Context) (*s3.Client, error) {
	opts := []func(*config.LoadOptions) error{config.WithRetryMaxAttempts(5)}
	if l.Region != "" {
		opts = append(opts, config.WithRegion(l.Region))
	}
	if l.Credentials != nil {
		opts = append(opts, config.WithCredentialsProvider(
			aws.NewCredentialsCache(l.Credentials, func(o *aws.CredentialsCacheOptions) { o.ExpiryWindow = time.Minute })))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("load AWS configuration: %w", err)
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	cfg.HTTPClient = traced(awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) {
		t.MaxIdleConnsPerHost = 64 // the default closes most connections of a parallel restore
	}))
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		// The location decides, not AWS_ENDPOINT_URL.
		o.BaseEndpoint = nil
		if l.Endpoint != "" {
			o.BaseEndpoint = aws.String(l.Endpoint)
			o.UsePathStyle = true
			// Many S3-compatible services reject the SDK's default checksums.
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		}
	}), nil
}

var processStart = time.Now()

// tracer logs one line per S3 request to stderr. Query strings and headers,
// which could carry signatures, are left out.
type tracer struct{ next aws.HTTPClient }

func traced(c aws.HTTPClient) aws.HTTPClient {
	if os.Getenv("TUPLEY_TRACE") == "" {
		return c
	}
	return tracer{c}
}

func (t tracer) Do(r *http.Request) (*http.Response, error) {
	start := time.Now()
	res, err := t.next.Do(r)
	status, key := "failed", r.URL.Path
	if err == nil {
		status = strconv.Itoa(res.StatusCode)
	}
	if r.Method == http.MethodGet && r.URL.Query().Get("list-type") != "" {
		key = "list " + r.URL.Query().Get("prefix")
	}
	fmt.Fprintf(os.Stderr, "s3 +%d ms: %s %s %s, %d ms\n", start.Sub(processStart).Milliseconds(), r.Method, key, status, time.Since(start).Milliseconds())
	return res, err
}
