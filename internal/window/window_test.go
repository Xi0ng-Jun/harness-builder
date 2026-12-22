package window

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestIntake(t *testing.T) {
	for _, raw := range []string{"", "0", "-1", "+2", "123.0", " 123", "123\n", "\uff11", "0000000000001", "253402300799", "18446744073709551616"} {
		t.Setenv("HB_INTAKE_DEADLINE", raw)
		if _, err := Intake(); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	t.Setenv("HB_INTAKE_DEADLINE", "253402300798")
	if end, err := Intake(); err != nil || Text(end) != "9999-12-31T23:59:58+00:00" {
		t.Fatal(end, err)
	}
}

func TestBound(t *testing.T) {
	if Earlier(0, 0) != 0 || Earlier(5, 0) != 5 || Earlier(0, 5) != 5 || Earlier(5, 7) != 5 || Earlier(7, 5) != 5 {
		t.Fatal("wrong window")
	}
	parent, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	child, closeChild := Bound(parent, time.Now().Unix()+3600)
	defer closeChild()
	want, _ := parent.Deadline()
	if got, ok := child.Deadline(); !ok || !got.Equal(want) {
		t.Fatal(got, want)
	}
	expired, stop := Bound(parent, 1)
	defer stop()
	if expired.Err() != context.DeadlineExceeded || !Expired(1) || Expired(0) {
		t.Fatal(expired.Err())
	}
}

// skew shifts the wall clock seen by wallContext, standing in for a clock step.
var skew atomic.Int64

func init() {
	wallNow = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
}

func TestWallClockStep(t *testing.T) {
	end := time.Now().Unix() + 3600
	ctx, cancel := Bound(t.Context(), end)
	defer cancel()
	child, closeChild := context.WithCancel(ctx)
	defer closeChild()
	if got, ok := ctx.Deadline(); !ok || !got.Equal(time.Unix(end, 0)) || ctx.Err() != nil {
		t.Fatal(got, ok, ctx.Err())
	}
	// The wall clock jumps past the window while the monotonic timer still has
	// an hour to go: the window must close within one poll interval.
	skew.Store(int64(time.Hour + time.Second))
	defer skew.Store(0)
	select {
	case <-child.Done():
	case <-time.After(5 * wallPoll):
		t.Fatal("wall-clock step not observed")
	}
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) || !errors.Is(child.Err(), context.DeadlineExceeded) {
		t.Fatal(ctx.Err(), child.Err())
	}
}

func TestWallClockCancel(t *testing.T) {
	parent, stopParent := context.WithCancel(t.Context())
	ctx, cancel := Bound(parent, time.Now().Unix()+3600)
	defer cancel()
	stopParent()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("parent cancellation not propagated")
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal(ctx.Err())
	}
	own, closeOwn := Bound(t.Context(), time.Now().Unix()+3600)
	closeOwn()
	if !errors.Is(own.Err(), context.Canceled) {
		t.Fatal(own.Err())
	}
	// Exactly at the boundary the window is closed.
	at, closeAt := Bound(t.Context(), time.Now().Unix())
	defer closeAt()
	if !errors.Is(at.Err(), context.DeadlineExceeded) {
		t.Fatal(at.Err())
	}
}
