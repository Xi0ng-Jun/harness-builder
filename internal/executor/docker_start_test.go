package executor

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestDockerStartConfirmation separates "proven not started" (requeue-safe)
// from "start unconfirmed", and always reports a start that was seen.
func TestDockerStartConfirmation(t *testing.T) {
	run := func(f *dockerFixture, cancelAfter time.Duration) (Result, error) {
		t.Helper()
		p, err := f.prepare()
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close(context.Background())
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		time.AfterFunc(cancelAfter, cancel)
		return p.Run(ctx, f.onStart)
	}
	t.Run("cancel while start pending is unconfirmed", func(t *testing.T) {
		f := newDockerFixture(t)
		f.write("start.sh", "sleep 30\n") // daemon never reports StartedAt
		res, err := run(f, 300*time.Millisecond)
		if !errors.Is(err, ErrStartUnconfirmed) || !errors.Is(err, context.Canceled) || errors.Is(err, ErrNotStarted) {
			t.Fatalf("err=%v", err)
		}
		if f.onStartHit.Load() != 0 || !res.Started.IsZero() {
			t.Fatalf("unseen start reported: %+v", res)
		}
	})
	t.Run("start seen while stopping is reported", func(t *testing.T) {
		f := newDockerFixture(t)
		f.write("start.sh", "sleep 30\n")
		d := f.goodInspect()
		d.State.StartedAt = time.Now().UTC().Format(time.RFC3339Nano)
		f.write("late-"+f.id+".json", f.docJSON(d))
		res, err := run(f, 300*time.Millisecond)
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrStartUnconfirmed) {
			t.Fatalf("err=%v", err)
		}
		if f.onStartHit.Load() != 1 || res.Started.IsZero() {
			t.Fatalf("seen start not reported: onStart=%d res=%+v", f.onStartHit.Load(), res)
		}
	})
	t.Run("close after start seen still reports start", func(t *testing.T) {
		f := newDockerFixture(t)
		f.setAfter(137)
		f.write("start.sh", "sleep 30\n")
		p, err := f.prepare()
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		var res Result
		go func() {
			defer close(done)
			res, err = p.Run(context.Background(), func(at time.Time) (time.Time, error) {
				f.onStartHit.Add(1)
				go p.Close(context.Background())
				return time.Time{}, nil
			})
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not return after Close")
		}
		if !errors.Is(err, ErrClosed) || f.onStartHit.Load() != 1 || res.Started.IsZero() {
			t.Fatalf("err=%v onStart=%d res=%+v", err, f.onStartHit.Load(), res)
		}
	})
}
