// Package window handles absolute Unix deadlines shared by intake and project commands.
package window

import (
	"context"
	"errors"
	"os"
	"strconv"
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
	return context.WithDeadline(parent, time.Unix(end, 0))
}
