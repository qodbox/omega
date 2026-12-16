package cache

import (
	"errors"
	"testing"
	"time"
)

func TestAWaiterOnAPanickingBuildGetsAnError(t *testing.T) {
	c := New()
	defer c.Close()

	release := make(chan struct{})
	builderDone := make(chan any, 1)
	go func() {
		defer func() { builderDone <- recover() }()
		_, _ = Remember(c, "report", time.Minute, func() (int, error) {
			<-release
			panic("database exploded")
		})
	}()

	// Wait until the builder holds the flight.
	deadline := time.Now().Add(2 * time.Second)
	for {
		c.flightMu.Lock()
		_, inFlight := c.flights["report"]
		c.flightMu.Unlock()
		if inFlight {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the builder never started")
		}
		time.Sleep(time.Millisecond)
	}

	type outcome struct {
		value    int
		err      error
		selfMade bool
	}
	waiter := make(chan outcome, 1)
	go func() {
		selfMade := false
		value, err := Remember(c, "report", time.Minute, func() (int, error) {
			selfMade = true
			return 7, nil
		})
		waiter <- outcome{value, err, selfMade}
	}()
	// Let the waiter join the flight before the builder panics.
	time.Sleep(100 * time.Millisecond)
	close(release)

	if recovered := <-builderDone; recovered == nil {
		t.Fatal("the builder's panic was swallowed")
	}
	got := <-waiter
	if got.selfMade {
		t.Skip("the waiter arrived after the flight ended; nothing to check")
	}
	if !errors.Is(got.err, ErrBuildPanicked) {
		t.Errorf("waiter got (%d, %v), want ErrBuildPanicked rather than a zero value", got.value, got.err)
	}
	if c.Has("report") {
		t.Error("a panicking build left a value in the cache")
	}
}

func TestCloseTwiceIsHarmless(t *testing.T) {
	c := New()
	c.Close()
	c.Close()
}
