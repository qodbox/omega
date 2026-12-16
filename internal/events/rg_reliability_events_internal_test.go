package events

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

// lockedBuffer is a log sink safe for the async listener's goroutine.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func TestAnAsyncListenerFailureIsLoggedNotLost(t *testing.T) {
	var logs lockedBuffer
	bus := New(zerolog.New(&logs))
	bus.ListenAsync("user.registered", "mailer", func(context.Context, any) error {
		return errors.New("smtp down")
	})
	bus.ListenAsync("user.registered", "crasher", func(context.Context, any) error {
		panic("boom")
	})

	if err := bus.Emit(context.Background(), "user.registered", nil); err != nil {
		t.Fatalf("an async failure reached the emitter: %v", err)
	}
	if !bus.Wait(2 * time.Second) {
		t.Fatal("async listeners did not finish")
	}

	out := logs.String()
	for _, want := range []string{`"listener":"mailer"`, "smtp down", `"listener":"crasher"`, "panic: boom", `"event":"user.registered"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log misses %s:\n%s", want, out)
		}
	}
}

func TestASyncListenerFailureStopsTheEmit(t *testing.T) {
	bus := New(zerolog.Nop())
	ran := false
	bus.Listen("order.paid", "first", func(context.Context, any) error { panic("bad listener") })
	bus.Listen("order.paid", "second", func(context.Context, any) error { ran = true; return nil })

	err := bus.Emit(context.Background(), "order.paid", nil)
	if err == nil || !strings.Contains(err.Error(), "panic: bad listener") {
		t.Fatalf("Emit = %v, want the panic as an error", err)
	}
	if ran {
		t.Error("the listener after a failing one ran")
	}
	if got := bus.Events()["order.paid"]; len(got) != 2 {
		t.Errorf("Events = %v", got)
	}
}
