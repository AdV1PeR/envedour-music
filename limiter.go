package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"gopkg.in/telebot.v3"
)

// errQueueTimeout is returned when a download waited for a pipeline slot
// longer than QUEUE_MAX_WAIT.
var errQueueTimeout = errors.New("queue wait exceeded")

// slotTicket represents one acquired pipeline slot. Release is idempotent:
// both the owning goroutine and the watchdog may call it, but the slot is
// returned to the limiter exactly once.
type slotTicket struct {
	lim      *downloadLimiter
	acquired time.Time
	once     sync.Once
}

// Release returns the slot to the limiter. Safe to call more than once.
func (t *slotTicket) Release() {
	t.once.Do(func() {
		if t.lim.forget(t) {
			<-t.lim.slots
		}
	})
}

// downloadLimiter bounds the heavy download pipelines. It also tracks how long
// each slot has been held so a watchdog can reclaim slots leaked by a bug.
type downloadLimiter struct {
	slots      chan struct{}
	staleAfter time.Duration

	mu   sync.Mutex
	held map[*slotTicket]time.Time
}

func newDownloadLimiter(size int, staleAfter time.Duration) *downloadLimiter {
	return &downloadLimiter{
		slots:      make(chan struct{}, size),
		staleAfter: staleAfter,
		held:       make(map[*slotTicket]time.Time),
	}
}

func (l *downloadLimiter) register(t *slotTicket) {
	l.mu.Lock()
	l.held[t] = t.acquired
	l.mu.Unlock()
}

// forget removes the ticket from the tracked set. It reports whether the
// caller now owns the corresponding channel token and must drain it.
func (l *downloadLimiter) forget(t *slotTicket) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.held[t]; !ok {
		return false
	}
	delete(l.held, t)
	return true
}

// editStatus is a nil-safe status edit used by the limiter; tests call it
// without a bot or a message.
func editStatus(b *telebot.Bot, status telebot.Editable, text string, opts ...interface{}) {
	if b == nil || status == nil {
		return
	}
	_, _ = b.Edit(status, text, opts...)
}

// acquire takes a slot. While waiting it edits status with a live counter and
// gives up when ctx is cancelled or QUEUE_MAX_WAIT elapses.
func (l *downloadLimiter) acquire(ctx context.Context, b *telebot.Bot, status telebot.Editable, busyText string) (*slotTicket, error) {
	ticket := &slotTicket{lim: l, acquired: time.Now()}

	select {
	case l.slots <- struct{}{}:
		l.register(ticket)
		return ticket, nil
	default:
	}

	editStatus(b, status, busyText+"\n⏳ Все конвейеры заняты — жду очереди...", &telebot.ReplyMarkup{})

	timer := time.NewTimer(queueMaxWait())
	defer timer.Stop()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	waited := 0
	for {
		select {
		case l.slots <- struct{}{}:
			ticket.acquired = time.Now()
			l.register(ticket)
			return ticket, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, errQueueTimeout
		case <-ticker.C:
			waited += 5
			editStatus(b, status, fmt.Sprintf("%s\n⏳ Жду очереди: %d сек...", busyText, waited), &telebot.ReplyMarkup{})
		}
	}
}

// sweepStale force-releases every slot held longer than staleAfter. It returns
// the number of reclaimed slots. This is a safety net: a leaked slot would
// otherwise wedge the queue until the service is restarted.
func (l *downloadLimiter) sweepStale(now time.Time) int {
	l.mu.Lock()
	var stale []*slotTicket
	for t, at := range l.held {
		if now.Sub(at) > l.staleAfter {
			stale = append(stale, t)
			delete(l.held, t)
		}
	}
	l.mu.Unlock()

	for _, t := range stale {
		// Mark the ticket released so the owner's deferred Release becomes a
		// no-op, then return the token to the limiter ourselves.
		t.once.Do(func() {})
		<-l.slots
		log.Printf("watchdog: force-released a download slot held for %s", now.Sub(t.acquired).Round(time.Second))
	}
	return len(stale)
}

// startSlotWatchdog periodically reclaims slots that have been held far longer
// than a job is allowed to run.
func startSlotWatchdog() {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for now := range ticker.C {
			dlLimiter.sweepStale(now)
		}
	}()
}
