package meta

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/s3test"
)

// eachStore runs a test on a directory and on (fake) S3.
func eachStore(t *testing.T, fn func(t *testing.T, loc engine.Location)) {
	t.Run("file", func(t *testing.T) { fn(t, engine.Location{Dir: t.TempDir()}) })
	t.Run("s3", func(t *testing.T) {
		srv := s3test.New("root/")
		defer srv.Close()
		loc, err := engine.ParseLocation("s3://"+s3test.Bucket+"/root", srv.URL, "us-east-1")
		if err != nil {
			t.Fatal(err)
		}
		loc.Credentials = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "id", SecretAccessKey: "key"}, nil
		})
		fn(t, loc)
	})
}

func TestPutIf(t *testing.T) {
	eachStore(t, func(t *testing.T, loc engine.Location) {
		ctx := context.Background()
		st, err := OpenStore(ctx, loc)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.Get(ctx, "a/x.json"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing key: %v", err)
		}
		v1, err := st.PutIf(ctx, "a/x.json", []byte("1"), "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.PutIf(ctx, "a/x.json", []byte("2"), ""); !errors.Is(err, ErrConflict) {
			t.Fatalf("create over existing: %v", err)
		}
		v2, err := st.PutIf(ctx, "a/x.json", []byte("2"), v1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.PutIf(ctx, "a/x.json", []byte("3"), v1); !errors.Is(err, ErrConflict) {
			t.Fatalf("stale version: %v", err)
		}
		b, v, err := st.Get(ctx, "a/x.json")
		if err != nil || string(b) != "2" || v != v2 {
			t.Fatalf("got %q %q %v", b, v, err)
		}
		names, err := st.List(ctx, "a")
		if err != nil || !reflect.DeepEqual(names, []string{"x.json"}) {
			t.Fatalf("list: %v %v", names, err)
		}
	})
}

func commitAs(ctx context.Context, r *Repo, writer string, n int, version string) error {
	head, _ := EncodeHead(Head{Step: n, Writer: writer})
	_, err := r.Commit(ctx, Step{Step: n, AgentSessionID: writer}, head, version, true, func() error { return nil })
	return err
}

func TestOneWriterWins(t *testing.T) {
	eachStore(t, func(t *testing.T, loc engine.Location) {
		ctx := context.Background()
		r, err := Open(ctx, loc)
		if err != nil {
			t.Fatal(err)
		}
		if err := commitAs(ctx, r, "first", 1, ""); err != nil {
			t.Fatal(err)
		}
		_, version, _, err := r.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var wins atomic.Int32
		var wg sync.WaitGroup
		for _, w := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := commitAs(ctx, r, w, 2, version)
				if err == nil {
					wins.Add(1)
				} else if !errors.Is(err, ErrConflict) {
					t.Errorf("writer %s: %v", w, err)
				}
			}()
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("%d writers won", wins.Load())
		}
	})
}

// A loser that replaced the winner's step record must put it back.
func TestLoserRestoresStepRecord(t *testing.T) {
	eachStore(t, func(t *testing.T, loc engine.Location) {
		ctx := context.Background()
		r, err := Open(ctx, loc)
		if err != nil {
			t.Fatal(err)
		}
		winnerHead, _ := EncodeHead(Head{Step: 1, Writer: "winner"})
		loserHead, _ := EncodeHead(Head{Step: 1, Writer: "loser"})
		var loserErr error
		// The winner has written its step record when the loser starts, and gets
		// the head first.
		_, err = r.Commit(ctx, Step{Step: 1, AgentSessionID: "winner"}, winnerHead, "", true, func() error {
			_, loserErr = r.Commit(ctx, Step{Step: 1, AgentSessionID: "loser"}, loserHead, "", true, func() error {
				_, err := r.Store.PutIf(ctx, "head.json", winnerHead, "")
				return err
			})
			return errors.New("stop here: the head is already written")
		})
		if err == nil || !errors.Is(loserErr, ErrConflict) {
			t.Fatalf("winner %v, loser %v", err, loserErr)
		}
		s, err := r.Step(ctx, 1)
		if err != nil || s.AgentSessionID != "winner" {
			t.Fatalf("step 1 belongs to %q, %v", s.AgentSessionID, err)
		}
	})
}

func TestCrashBeforeHead(t *testing.T) {
	eachStore(t, func(t *testing.T, loc engine.Location) {
		ctx := context.Background()
		r, err := Open(ctx, loc)
		if err != nil {
			t.Fatal(err)
		}
		if err := commitAs(ctx, r, "w", 1, ""); err != nil {
			t.Fatal(err)
		}
		_, version, before, _ := r.Head(ctx)
		crash := errors.New("crash")
		if _, err := r.Commit(ctx, Step{Step: 2, AgentSessionID: "orphan"}, []byte("{}"), version, true, func() error { return crash }); !errors.Is(err, crash) {
			t.Fatal(err)
		}
		if _, _, after, _ := r.Head(ctx); string(after) != string(before) {
			t.Fatalf("head changed to %s", after)
		}
		// Without a fresh look at the head, the orphan is not replaced.
		if _, err := r.Commit(ctx, Step{Step: 2}, []byte("{}"), version, false, func() error { return nil }); !errors.Is(err, ErrConflict) {
			t.Fatalf("replaced a record without permission: %v", err)
		}
		// The orphan record does not get in the way of the next save.
		if err := commitAs(ctx, r, "retry", 2, version); err != nil {
			t.Fatal(err)
		}
		if s, err := r.Step(ctx, 2); err != nil || s.AgentSessionID != "retry" {
			t.Fatalf("%+v %v", s, err)
		}
	})
}

func TestSessionIDs(t *testing.T) {
	if id := NewSessionID(); !ValidSessionID(id) || len(id) != 30 {
		t.Errorf("bad new ID %q", id)
	}
	for _, id := range []string{"", "ses_", "ses_../../../../etc/passwd000000", "01MAVV9PRS87H34DDXYKAER21K", "ses_01MAVV9PRS87H34DDXYKAER21"} {
		if ValidSessionID(id) {
			t.Errorf("%q accepted", id)
		}
	}
}
