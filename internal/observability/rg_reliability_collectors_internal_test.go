package observability

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestRenderAppendsTheCollectorsAndStopsAtAFailingOne(t *testing.T) {
	metrics := New()
	metrics.Collect(func(w io.Writer) error {
		_, err := io.WriteString(w, "first_series 1\n")
		return err
	})
	metrics.Collect(func(io.Writer) error { return errors.New("broken writer") })
	metrics.Collect(func(w io.Writer) error {
		_, err := io.WriteString(w, "after_failure 1\n")
		return err
	})

	out := metrics.Render()
	if !strings.Contains(out, "omega_uptime_seconds") {
		t.Errorf("built-in series missing:\n%s", out)
	}
	if !strings.Contains(out, "first_series 1\n") {
		t.Errorf("collector output missing:\n%s", out)
	}
	if strings.Contains(out, "after_failure") {
		t.Error("collectors kept writing after one reported a broken writer")
	}
}

func TestCollectorsAreScopedToTheirMetrics(t *testing.T) {
	one, other := New(), New()
	one.Collect(func(w io.Writer) error {
		_, err := io.WriteString(w, "only_on_one 1\n")
		return err
	})
	if strings.Contains(other.Render(), "only_on_one") {
		t.Error("a collector registered on one Metrics showed on another")
	}
}
