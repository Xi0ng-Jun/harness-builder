// Package window handles absolute Unix deadlines shared by intake and project commands.
package window

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync"
	"time"
)

func Valid(seconds int64) bool { return seconds > 0 && seconds < 253402300799 }

func Intake() (int64, error) {
	raw, ok := os.LookupEnv("HB_INTAKE_DEADLINE")
	if !ok {
		return 0, nil
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || len(raw) > 12 || !Valid(int64(n)) {
		return 0, errors.New("Invalid intake deadline.")
	}
	return int64(n), nil
}

// Zero denotes an absent limit, never a supplied timestamp.
func Earlier(a, b int64) int64 {
	if a == 0 || b != 0 && b < a {
		return b
	}
	return a
}

func Expired(end int64) bool { return end != 0 && time.Now().Unix() >= end }

func Text(end int64) string { return time.Unix(end, 0).UTC().Format("2006-01-02T15:04:05-07:00") }

func Bound(parent context.Context, end int64) (context.Context, context.CancelFunc) {
	if end == 0 {
		return context.WithCancel(parent)
	}
	stop := time.Unix(end, 0)
	if cur, ok := parent.Deadline(); ok && cur.Before(stop) {
		return context.WithCancel(parent)
	}
	return wallDeadline(parent, stop)
}

// The project window is an absolute Unix time. Go timers follow the monotonic
// clock, so after a wall-clock step (common on WSL and resumed VMs) a plain
// context deadline can fire seconds before or after the stated instant while
// wall-clock checks elsewhere already disagree. This context follows the wall
// clock: it re-reads it at least every poll interval and reports
// context.DeadlineExceeded to itself and every descendant once the window has
// closed.
type wallContext struct {
	context.Context
	end  time.Time
	done chan struct{}
	once sync.Once
	mu   sync.Mutex
	err  error
}

var (
	wallNow  = time.Now
	wallPoll = 250 * time.Millisecond
)

func wallDeadline(parent context.Context, end time.Time) (context.Context, context.CancelFunc) {
	c := &wallContext{Context: parent, end: end, done: make(chan struct{})}
	if !wallNow().Before(end) {
		c.finish(context.DeadlineExceeded)
		return c, func() {}
	}
	go c.watch()
	return c, func() { c.finish(context.Canceled) }
}

func (c *wallContext) watch() {
	for {
		wait := min(c.end.Sub(wallNow()), wallPoll)
		if wait <= 0 {
			c.finish(context.DeadlineExceeded)
			return
		}
		t := time.NewTimer(wait)
		select {
		case <-c.done:
			t.Stop()
			return
		case <-c.Context.Done():
			t.Stop()
			c.finish(c.Context.Err())
			return
		case <-t.C:
		}
	}
}

func (c *wallContext) finish(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.done)
	})
}

func (c *wallContext) Deadline() (time.Time, bool) { return c.end, true }
func (c *wallContext) Done() <-chan struct{}       { return c.done }
func (c *wallContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}
