package queue

import (
	"context"
	"fmt"
	"io"
	"sort"
	"time"
)

// metricsWriter keeps the first write error, so that a scrape stops at a
// broken connection instead of formatting lines nobody receives.
type metricsWriter struct {
	w   io.Writer
	err error
}

func (m *metricsWriter) printf(format string, args ...any) {
	if m.err != nil {
		return
	}
	_, m.err = fmt.Fprintf(m.w, format, args...)
}

// WriteMetrics writes the queue counters of this process and the depth of
// the jobs table in the Prometheus text format. The depth is read from the
// database, so every process (API, worker) reports the same numbers; the
// counters are per process.
//
// omega_queue_store_up says whether that read worked: when the database is
// unreachable the depth is missing, and the gauge at 0 is what an alert can
// fire on. The error returned is the writer's, never the database's.
func (q *Queue) WriteMetrics(w io.Writer) error {
	out := &metricsWriter{w: w}
	stats := q.Stats()
	counters := []struct {
		name, help string
		value      int64
	}{
		{"omega_queue_jobs_processed_total", "Jobs completed by this process", stats.Processed},
		{"omega_queue_jobs_failed_total", "Jobs that gave up in this process", stats.Failed},
		{"omega_queue_jobs_retried_total", "Failed attempts scheduled again by this process", stats.Retried},
		{"omega_queue_jobs_interrupted_total", "Jobs released by a shutdown of this process", stats.Interrupted},
		{"omega_queue_jobs_reclaimed_total", "Jobs taken back from dead workers by this process", stats.Reclaimed},
		{"omega_queue_jobs_lost_total", "Runs whose claim was taken by another worker", stats.Lost},
		{"omega_queue_store_errors_total", "Job statuses this process could not record", stats.StoreErrors},
	}
	for _, counter := range counters {
		out.printf("# HELP %s %s\n# TYPE %s counter\n%s %d\n",
			counter.name, counter.help, counter.name, counter.name, counter.value)
	}

	if q.store == nil {
		return out.err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	counts, err := q.store.Counts(ctx)

	up := 1
	if err != nil {
		up = 0
	}
	out.printf("# HELP omega_queue_store_up Whether the jobs table could be read (1) or not (0)\n"+
		"# TYPE omega_queue_store_up gauge\nomega_queue_store_up %d\n", up)
	if err != nil {
		return out.err
	}

	statuses := make([]string, 0, len(counts))
	for status := range counts {
		statuses = append(statuses, status)
	}
	sort.Strings(statuses)

	out.printf("# HELP omega_queue_jobs Jobs in the table per status\n# TYPE omega_queue_jobs gauge\n")
	for _, status := range statuses {
		out.printf("omega_queue_jobs{status=%q} %d\n", status, counts[status])
	}
	return out.err
}
