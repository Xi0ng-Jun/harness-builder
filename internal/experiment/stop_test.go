package experiment

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"harness-builder/internal/ledger"
)

func TestStopOrdersAdmission(t *testing.T) {
	root := t.TempDir()
	s := &Session{State: root, Log: filepath.Join(root, "ledger")}
	if err := os.Mkdir(s.Log, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.lock(true); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := RequestStop(root); err == nil {
		t.Fatal("lock alone is not a running controller")
	}
	stopping, stop := context.WithCancel(context.Background())
	defer stop()
	r := &Runtime{Session: s, ctx: t.Context(), stopping: stopping, stopWork: stop}
	closeControl, err := r.ListenStop()
	if err != nil {
		t.Fatal(err)
	}
	defer closeControl()
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				if pid, err := RequestStop(root); err != nil || pid != os.Getpid() {
					t.Error(pid, err)
				}
			} else if err := r.begin(event{"run_started", Object{"run": i}}); err != nil && !errors.Is(err, ErrStopped) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if err := r.begin(event{"dev_session_started", Object{}}); !errors.Is(err, ErrStopped) {
		t.Fatal(err)
	}
	seen := false
	_, err = ledger.Read(s.Log, func(entry ledger.Record) error {
		if seen {
			t.Fatalf("unexpected event after stop: %s", entry.Kind)
		}
		seen = entry.Kind == "stop_requested"
		return nil
	})
	if err != nil || !seen {
		t.Fatal(err, seen)
	}
}
