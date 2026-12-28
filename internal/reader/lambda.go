package reader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"runtime/debug"
	"strconv"
	"time"
)

// Serve speaks the Lambda runtime API at host (AWS_LAMBDA_RUNTIME_API) until ctx
// ends or the API fails. Each event goes to handle, whose result is the response.
func Serve(ctx context.Context, host string, l *log.Logger, handle func(ctx context.Context, event []byte) []byte) error {
	base := "http://" + host + "/2018-06-01/runtime/invocation/"
	// Waiting for the next event can take any time, so there is no timeout.
	cli := &http.Client{Transport: &http.Transport{}}
	post := func(id, kind string, header http.Header, body []byte) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+id+"/"+kind, bytes.NewReader(body))
		if err != nil {
			return err
		}
		for k, v := range header {
			req.Header[k] = v
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := cli.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		if res.StatusCode/100 != 2 {
			return fmt.Errorf("the runtime API answered %d to a %s", res.StatusCode, kind)
		}
		return nil
	}
	for {
		id, deadline, event, err := next(ctx, cli, base+"next")
		if err != nil {
			return err
		}
		body, err := call(ctx, deadline, l, handle, event)
		if err != nil {
			fail, _ := json.Marshal(map[string]string{"errorType": "Reader.Panic", "errorMessage": err.Error()})
			err = post(id, "error", http.Header{"Lambda-Runtime-Function-Error-Type": {"Reader.Panic"}}, fail)
		} else {
			err = post(id, "response", nil, body)
		}
		if err != nil {
			return err
		}
	}
}

func next(ctx context.Context, cli *http.Client, url string) (id string, deadline time.Time, event []byte, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", deadline, nil, err
	}
	res, err := cli.Do(req)
	if err != nil {
		return "", deadline, nil, err
	}
	defer res.Body.Close()
	if event, err = io.ReadAll(res.Body); err != nil {
		return "", deadline, nil, err
	}
	id = res.Header.Get("Lambda-Runtime-Aws-Request-Id")
	if res.StatusCode != http.StatusOK || id == "" {
		return "", deadline, nil, fmt.Errorf("the runtime API answered %d to next", res.StatusCode)
	}
	if ms, err := strconv.ParseInt(res.Header.Get("Lambda-Runtime-Deadline-Ms"), 10, 64); err == nil {
		// Leave time to answer. The API stops waiting some seconds before that.
		deadline = time.UnixMilli(ms).Add(-5 * time.Second)
	}
	return id, deadline, event, nil
}

func call(ctx context.Context, deadline time.Time, l *log.Logger, handle func(context.Context, []byte) []byte, event []byte) (body []byte, err error) {
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	defer func() {
		if r := recover(); r != nil {
			// The value may quote data. The stack does not.
			l.Printf("panic (%T)\n%s", r, debug.Stack())
			body, err = nil, errors.New("the reader failed")
		}
	}()
	return handle(ctx, event), nil
}
