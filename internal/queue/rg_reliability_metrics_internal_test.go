package queue

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

var errBroken = errors.New("broken")

// brokenWriter fails every write after the first n.
type brokenWriter struct {
	n      int
	writes int
}

func (b *brokenWriter) Write(p []byte) (int, error) {
	b.writes++
	if b.writes > b.n {
		return 0, errBroken
	}
	return len(p), nil
}

// downStore is a store whose database is unreachable.
type downStore struct{ Store }

func (downStore) Counts(context.Context) (map[string]int64, error) {
	return nil, errors.New("dial tcp: connection refused")
}

func TestWriteMetricsReportsAndStopsAtTheFirstWriteError(t *testing.T) {
	writer := &brokenWriter{n: 1}
	err := New(NewStore(sqliteFile(t))).WriteMetrics(writer)
	if !errors.Is(err, errBroken) {
		t.Fatalf("WriteMetrics = %v, want the writer's error", err)
	}
	if writer.writes != 2 {
		t.Errorf("%d writes after the failure, want the scrape to stop at it", writer.writes-2)
	}
}

func TestWriteMetricsSaysWhetherTheJobsTableIsReadable(t *testing.T) {
	var up bytes.Buffer
	if err := New(NewStore(sqliteFile(t))).WriteMetrics(&up); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(up.String(), "omega_queue_store_up 1\n") {
		t.Errorf("healthy store, metrics:\n%s", up.String())
	}

	var down bytes.Buffer
	if err := New(downStore{}).WriteMetrics(&down); err != nil {
		t.Fatalf("a database error became a write error: %v", err)
	}
	if !strings.Contains(down.String(), "omega_queue_store_up 0\n") {
		t.Errorf("unreachable store, metrics:\n%s", down.String())
	}
	if strings.Contains(down.String(), "omega_queue_jobs{") {
		t.Error("a depth was reported although the table could not be read")
	}
	if !strings.Contains(down.String(), "omega_queue_jobs_processed_total 0") {
		t.Error("the process counters disappeared with the database")
	}
}

func TestJitterStaysWithinItsBound(t *testing.T) {
	if jitter(0) != 0 || jitter(-time.Second) != 0 {
		t.Error("a non-positive bound gave a jitter")
	}
	seen := map[time.Duration]bool{}
	for range 500 {
		got := jitter(10)
		if got < 0 || got > 10 {
			t.Fatalf("jitter(10) = %v", got)
		}
		seen[got] = true
	}
	if len(seen) < 5 {
		t.Errorf("jitter(10) took only %d values in 500 draws", len(seen))
	}
}
