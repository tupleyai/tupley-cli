package cloud

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNew(t *testing.T) {
	for base, ok := range map[string]bool{
		"https://api.example.com": true, "http://127.0.0.1:1": true, "http://localhost:1": true, "http://[::1]:1": true,
		"http://api.example.com": false, "http://localhost.example.com": false, "": false, "ftp://x": false,
	} {
		if _, err := New(base, "tup_x"); (err == nil) != ok {
			t.Errorf("New(%q): %v", base, err)
		}
	}
	if _, err := New("https://api.example.com", ""); err == nil {
		t.Error("empty token accepted")
	}
}

func TestErrors(t *testing.T) {
	for _, c := range []struct {
		status           int
		body, retry, has string
	}{
		{429, `{"error":{"code":"rate_limited","message":"slow down"}}`, "7", "slow down (rate_limited, HTTP 429), retry after 7s"},
		{502, `<html>`, "", "Bad Gateway"},
		{200, `not json`, "", "unexpected answer"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if c.retry != "" {
				w.Header().Set("Retry-After", c.retry)
			}
			w.WriteHeader(c.status)
			w.Write([]byte(c.body))
		}))
		cli, err := New(srv.URL, "tup_secret")
		if err != nil {
			t.Fatal(err)
		}
		_, err = cli.CreateSession(context.Background(), NewSession{})
		if err == nil || !strings.Contains(err.Error(), c.has) || strings.Contains(err.Error(), "tup_secret") {
			t.Errorf("%d: %v", c.status, err)
		}
		var e *Error
		if errors.As(err, &e) && e.Status != c.status {
			t.Errorf("status %d", e.Status)
		}
		srv.Close()
	}
}
