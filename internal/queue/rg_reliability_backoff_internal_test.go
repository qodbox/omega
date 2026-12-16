package queue

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// unreachable is a store whose database is down for every claim.
type unreachable struct {
	Store
	claims atomic.Int32
}

func (u *unreachable) Claim(context.Context, []string, time.Time) (*Entry, error) {
	u.claims.Add(1)
	return nil, errors.New("dial tcp: connection refused")
}

func (u *unreachable) Reclaim(context.Context, time.Time) (int64, int64, error) {
	return 0, 0, errors.New("dial tcp: connection refused")
}

func TestAWorkerBacksOffWhileTheDatabaseIsDown(t *testing.T) {
	store := &unreachable{}
	worker := New(store)
	stop := startWorker(t, worker, fast(WorkerOptions{Poll: 10 * time.Millisecond}))
	time.Sleep(time.Second)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	// Polling every 10ms would make about 100 claims in a second; doubling
	// from 10ms makes about 7 (10+20+40+80+160+320+640ms > 1s).
	if got := store.claims.Load(); got > 12 {
		t.Errorf("%d claims in one second against a database that is down, want a backoff", got)
	}
}

func TestClaimBackoffDoublesUpToItsCap(t *testing.T) {
	cases := map[int]time.Duration{
		1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 5: 16 * time.Second,
		6: maxClaimBackoff, 100: maxClaimBackoff,
	}
	for failures, want := range cases {
		if got := claimBackoff(time.Second, failures); got != want {
			t.Errorf("claimBackoff(1s, %d) = %v, want %v", failures, got, want)
		}
	}
}
