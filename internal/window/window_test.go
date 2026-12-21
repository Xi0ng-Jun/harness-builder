package window

import (
	"context"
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
