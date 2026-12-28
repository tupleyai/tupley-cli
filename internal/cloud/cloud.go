// Package cloud is a client for the Tupley Cloud API.
package cloud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

// Client talks to one API with one key.
type Client struct {
	// CacheDir keeps the credentials for saving between processes, if set. They are
	// readable by the user only, like the API key itself.
	CacheDir string

	base  string
	token string
	http  *http.Client
}

// New returns a client. Plain http is accepted for loopback addresses only,
// because every request carries the API key.
func New(base, token string) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid API URL %q", base)
	}
	ip := net.ParseIP(u.Hostname())
	loopback := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return nil, fmt.Errorf("API URL %q must use https", base)
	}
	if token == "" {
		return nil, errors.New("no Tupley Cloud API key: run `tupley login --token tup_...` or set TUPLEY_TOKEN")
	}
	return &Client{base: base, token: token, http: &http.Client{Timeout: 30 * time.Second}}, nil
}

// PlanLimit is the code of a 402 answer: the plan's sessions or storage are used up.
const PlanLimit = "plan_limit"

// BillingURL is where a plan is changed.
const BillingURL = "https://app.tupley.ai/billing"

// Error is an error answer from the API.
type Error struct {
	Status  int
	Code    string
	Message string
	Details struct {
		HeadStep *int `json:"headStep"`
	}
	RetryAfter string
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("Tupley Cloud: %s (%s, HTTP %d)", e.Message, e.Code, e.Status)
	if e.Code == PlanLimit {
		msg += "; upgrade at " + BillingURL
	}
	if e.RetryAfter != "" {
		msg += ", retry after " + e.RetryAfter + "s"
	}
	return msg
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("User-Agent", "tupley-cli")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("Tupley Cloud: %w", err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("Tupley Cloud: %w", err)
	}
	if res.StatusCode >= 300 {
		var env struct {
			Error struct {
				Code    string
				Message string
				Details struct {
					HeadStep *int `json:"headStep"`
				}
			}
		}
		e := &Error{Status: res.StatusCode, Code: "http_error", Message: http.StatusText(res.StatusCode), RetryAfter: res.Header.Get("Retry-After")}
		if json.Unmarshal(b, &env) == nil && env.Error.Code != "" {
			e.Code, e.Message, e.Details = env.Error.Code, env.Error.Message, env.Error.Details
		}
		return e
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("Tupley Cloud: unexpected answer to %s %s: %w", method, path, err)
	}
	return nil
}

// Session is the API's session object.
type Session struct {
	ID            string       `json:"id"`
	Name          string       `json:"name"`
	Agent         string       `json:"agent"`
	Status        string       `json:"status"`
	WorkspacePath string       `json:"workspacePath"`
	Parent        *meta.Parent `json:"parent"`
	HeadStep      int          `json:"headStep"`
	CreatedAt     time.Time    `json:"createdAt"`
	UpdatedAt     time.Time    `json:"updatedAt"`
}

// NewSession is the body of a create request.
type NewSession struct {
	Name          string       `json:"name,omitempty"`
	Agent         string       `json:"agent"`
	WorkspacePath string       `json:"workspacePath"`
	Parent        *meta.Parent `json:"parent,omitempty"`
}

// CreateSession registers a session.
func (c *Client) CreateSession(ctx context.Context, n NewSession) (Session, error) {
	var out struct{ Session Session }
	err := c.do(ctx, "POST", "/v1/sessions", n, &out)
	return out.Session, err
}

// ListSessions returns every session of the organisation.
func (c *Client) ListSessions(ctx context.Context) ([]Session, error) {
	var all []Session
	cursor := ""
	for {
		path := "/v1/sessions"
		if cursor != "" {
			path += "?cursor=" + url.QueryEscape(cursor)
		}
		var page struct {
			Sessions   []Session
			NextCursor string
		}
		if err := c.do(ctx, "GET", path, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Sessions...)
		if page.NextCursor == "" || page.NextCursor == cursor {
			return all, nil
		}
		cursor = page.NextCursor
	}
}

// Access is storage access to one session.
type Access struct {
	Location     engine.Location // of the session, not of the root
	RepoPassword string
	Cached       bool // from an earlier process
}

// Purposes of a credentials request. Only a restore counts as one for billing
// and retention.
const (
	PurposeRestore = "restore"
	PurposeRead    = "read"
)

// Credentials returns short-lived storage access. Mode is "rw" or "ro"; purpose
// may be empty. The credentials renew themselves when they are about to expire.
func (c *Client) Credentials(ctx context.Context, sessionID, mode, purpose string) (Access, error) {
	save := mode == "rw" && purpose == ""
	var first issued
	cached := false
	if save {
		first, cached = c.load(sessionID)
	}
	if !cached {
		var err error
		if first, err = c.issue(ctx, sessionID, mode, purpose); err != nil {
			return Access{}, err
		}
		if save {
			c.store(sessionID, first)
		}
	}
	loc, err := engine.ParseLocation("s3://"+first.Bucket+"/"+first.Prefix, first.Endpoint, first.Region)
	if err != nil {
		return Access{}, err
	}
	var mu sync.Mutex
	unused := &first
	loc.Credentials = aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		mu.Lock()
		defer mu.Unlock()
		if unused != nil {
			cr := unused.credentials()
			unused = nil
			return cr, nil
		}
		// Renewing is not another restore.
		next, err := c.issue(ctx, sessionID, mode, PurposeRead)
		if err != nil {
			return aws.Credentials{}, fmt.Errorf("renew storage credentials: %w", err)
		}
		return next.credentials(), nil
	})
	return Access{Location: loc, RepoPassword: first.RepoPassword, Cached: cached}, nil
}

// Cached credentials must be good for at least this long, which covers a save.
const minLifetime = 5 * time.Minute

// cacheFile is different for every API and key.
func (c *Client) cacheFile(sessionID string) string {
	h := sha256.Sum256([]byte(c.base + "\n" + c.token + "\n" + sessionID))
	return filepath.Join(c.CacheDir, hex.EncodeToString(h[:16])+".json")
}

func (c *Client) load(sessionID string) (i issued, ok bool) {
	if c.CacheDir == "" {
		return i, false
	}
	b, err := os.ReadFile(c.cacheFile(sessionID))
	if err != nil || json.Unmarshal(b, &i) != nil || i.check() != nil || time.Until(i.Expiration) < minLifetime {
		return issued{}, false
	}
	return i, true
}

// store keeps credentials for the next process. Failing to only costs a request.
func (c *Client) store(sessionID string, i issued) {
	if c.CacheDir == "" || time.Until(i.Expiration) < minLifetime {
		return
	}
	b, err := json.Marshal(i)
	if err != nil || os.MkdirAll(c.CacheDir, 0o700) != nil {
		return
	}
	// Those of finished sessions would stay for ever.
	old, _ := filepath.Glob(filepath.Join(c.CacheDir, "*"))
	for _, p := range old {
		if st, err := os.Stat(p); err == nil && time.Since(st.ModTime()) > 24*time.Hour {
			os.Remove(p)
		}
	}
	tmp, err := os.CreateTemp(c.CacheDir, ".tmp-*") // mode 0600
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if errors.Join(err, tmp.Close()) == nil {
		_ = os.Rename(tmp.Name(), c.cacheFile(sessionID))
	}
}

// Forget drops the cached credentials of a session.
func (c *Client) Forget(sessionID string) {
	if c.CacheDir != "" {
		os.Remove(c.cacheFile(sessionID))
	}
}

func (i issued) check() error {
	if i.Bucket == "" || i.Prefix == "" || i.AccessKeyID == "" || i.RepoPassword == "" {
		return errors.New("Tupley Cloud: incomplete credentials answer")
	}
	return nil
}

type issued struct {
	AccessKeyID     string    `json:"accessKeyId"`
	SecretAccessKey string    `json:"secretAccessKey"`
	SessionToken    string    `json:"sessionToken"`
	Expiration      time.Time `json:"expiration"`
	Bucket          string    `json:"bucket"`
	Prefix          string    `json:"prefix"`
	Region          string    `json:"region"`
	Endpoint        string    `json:"endpoint"` // only sent by non-AWS deployments
	RepoPassword    string    `json:"repoPassword"`
}

func (i issued) credentials() aws.Credentials {
	return aws.Credentials{
		AccessKeyID: i.AccessKeyID, SecretAccessKey: i.SecretAccessKey, SessionToken: i.SessionToken,
		Source: "Tupley Cloud", CanExpire: !i.Expiration.IsZero(), Expires: i.Expiration,
	}
}

func (c *Client) issue(ctx context.Context, sessionID, mode, purpose string) (issued, error) {
	var out issued
	body := map[string]string{"mode": mode}
	if purpose != "" {
		body["purpose"] = purpose
	}
	err := c.do(ctx, "POST", "/v1/sessions/"+url.PathEscape(sessionID)+"/credentials", body, &out)
	if err != nil {
		return out, err
	}
	return out, out.check()
}

// PostCheckpoint records a step. load returns the record of an earlier step; it
// is used to send steps the API missed, for example after a network failure.
func (c *Client) PostCheckpoint(ctx context.Context, step meta.Step, load func(n int) (meta.Step, error)) error {
	post := func(s meta.Step) error {
		return c.do(ctx, "POST", "/v1/sessions/"+url.PathEscape(s.SessionID)+"/checkpoints", s, nil)
	}
	err := post(step)
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusConflict || e.Details.HeadStep == nil {
		return err
	}
	for n := *e.Details.HeadStep + 1; n < step.Step; n++ {
		s, err := load(n)
		if err != nil {
			return err
		}
		if err := post(s); err != nil {
			return err
		}
	}
	if *e.Details.HeadStep >= step.Step {
		return nil // an earlier attempt got through
	}
	return post(step)
}
