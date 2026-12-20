package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSlotReleaseIsIdempotent(t *testing.T) {
	l := newDownloadLimiter(1, time.Hour)

	ticket, err := l.acquire(context.Background(), nil, nil, "busy")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	ticket.Release()
	ticket.Release() // must not drain a second token or panic

	// The freed slot must be immediately available again.
	ticket2, err := l.acquire(context.Background(), nil, nil, "busy")
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	if ticket2 == nil {
		t.Fatal("second acquire returned nil ticket")
	}
	ticket2.Release()
}

func TestFailedTrackCannotLeakSlot(t *testing.T) {
	l := newDownloadLimiter(1, time.Hour)

	// Simulate a per-track helper: acquire, then hit an error path that defers
	// the release.
	func() {
		ticket, err := l.acquire(context.Background(), nil, nil, "busy")
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		defer ticket.Release()
	}()

	done := make(chan struct{})
	go func() {
		ticket, err := l.acquire(context.Background(), nil, nil, "busy")
		if err == nil {
			ticket.Release()
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("slot leaked: a failed track left the limiter wedged")
	}
}

func TestQueueWaitTimesOut(t *testing.T) {
	t.Setenv("QUEUE_MAX_WAIT", "50ms")
	l := newDownloadLimiter(1, time.Hour)

	held, err := l.acquire(context.Background(), nil, nil, "busy")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer held.Release()

	start := time.Now()
	if _, err := l.acquire(context.Background(), nil, nil, "busy"); !errors.Is(err, errQueueTimeout) {
		t.Fatalf("want errQueueTimeout, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("queue timeout took too long: %s", elapsed)
	}
}

func TestQueueWaitHonoursContextCancel(t *testing.T) {
	t.Setenv("QUEUE_MAX_WAIT", "10m")
	l := newDownloadLimiter(1, time.Hour)

	held, err := l.acquire(context.Background(), nil, nil, "busy")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer held.Release()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	if _, err := l.acquire(ctx, nil, nil, "busy"); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

func TestWatchdogReclaimsLeakedSlot(t *testing.T) {
	l := newDownloadLimiter(1, 10*time.Minute)

	leaked, err := l.acquire(context.Background(), nil, nil, "busy")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}

	if n := l.sweepStale(time.Now().Add(11 * time.Minute)); n != 1 {
		t.Fatalf("sweepStale reclaimed %d slots, want 1", n)
	}

	// A slot must be free again.
	next, err := l.acquire(context.Background(), nil, nil, "busy")
	if err != nil {
		t.Fatalf("acquire after sweep: %v", err)
	}

	// The leaked ticket's late Release must not steal the new holder's slot.
	leaked.Release()
	if got := len(l.slots); got != 1 {
		t.Fatalf("late release stole a slot: held tokens = %d, want 1", got)
	}
	next.Release()
}

func TestSweepStaleLeavesFreshSlots(t *testing.T) {
	l := newDownloadLimiter(1, 10*time.Minute)

	ticket, err := l.acquire(context.Background(), nil, nil, "busy")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer ticket.Release()

	if n := l.sweepStale(time.Now()); n != 0 {
		t.Fatalf("sweepStale reclaimed %d fresh slots, want 0", n)
	}
}
