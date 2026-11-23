package board

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestSWR(t *testing.T) {
	c := newSWR[int](time.Minute, 10*time.Second)
	clock := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return clock }
	var n atomic.Int32
	done := make(chan struct{}, 10)
	fetch := func(context.Context) (int, error) {
		v := int(n.Add(1))
		done <- struct{}{}
		return v, nil
	}

	if _, err := c.get(t.Context(), "k", true, fetch); !errors.Is(err, errNotCached) {
		t.Fatalf("cachedOnly with nothing cached: %v", err)
	}
	if v, err := c.get(t.Context(), "k", false, fetch); v != 1 || err != nil {
		t.Fatalf("first fetch: %d %v", v, err)
	}
	<-done
	if v, _ := c.get(t.Context(), "k", true, fetch); v != 1 || n.Load() != 1 {
		t.Fatalf("fresh value must come from cache: %d (%d fetches)", v, n.Load())
	}

	// Stale: the old value comes back at once, a refresh runs behind it.
	clock = clock.Add(2 * time.Minute)
	if v, _ := c.get(t.Context(), "k", true, fetch); v != 1 {
		t.Fatalf("stale value must be served: %d", v)
	}
	<-done
	deadline := time.Now().Add(2 * time.Second)
	for {
		if v, _ := c.get(t.Context(), "k", true, fetch); v == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background refresh not stored")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A failed refresh keeps the last good value.
	clock = clock.Add(2 * time.Minute)
	failed := make(chan struct{})
	c.get(t.Context(), "k", true, func(context.Context) (int, error) {
		defer close(failed)
		return 0, errors.New("pagerduty down")
	})
	<-failed
	time.Sleep(10 * time.Millisecond)
	if v, err := c.get(t.Context(), "k", true, fetch); v != 2 || err != nil {
		t.Errorf("after a failed refresh: %d %v, want the last good value", v, err)
	}
}
