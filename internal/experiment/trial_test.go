package experiment

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSettleTrial(t *testing.T) {
	end := time.Unix(1_900_000_000, 0)
	upstream := errors.New("solver failed")
	live := context.Background()
	stopped, stop := context.WithCancel(live)
	stop()
	expired, closeExpired := context.WithDeadline(live, time.Now().Add(-time.Second))
	defer closeExpired()
	for _, c := range []struct {
		name string
		ctx  context.Context
		end  time.Time
		now  time.Time
		err  error
		want error
	}{
		// The solver's run completed with an invalid record because the gateway
		// cut the call, before this context's timer fired.
		{"window closed, own timer late", live, end, end.Add(time.Millisecond), nil, context.DeadlineExceeded},
		{"exactly at boundary", live, end, end, nil, context.DeadlineExceeded},
		{"boundary beats upstream error", live, end, end, upstream, context.DeadlineExceeded},
		{"boundary beats interrupt", stopped, end, end, nil, context.DeadlineExceeded},
		{"just inside window", live, end, end.Add(-time.Nanosecond), nil, nil},
		{"upstream error inside window", live, end, end.Add(-time.Second), upstream, upstream},
		{"interrupt inside window", stopped, end, end.Add(-time.Second), upstream, context.Canceled},
		{"timer fired", expired, time.Time{}, end, nil, context.DeadlineExceeded},
		{"no deadline", live, time.Time{}, end, upstream, upstream},
	} {
		if got := settleTrial(c.ctx, c.end, c.now, c.err); !errors.Is(got, c.want) && got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
