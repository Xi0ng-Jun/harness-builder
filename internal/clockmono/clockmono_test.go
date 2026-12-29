package clockmono

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStartClockNowIsMonotonicAndTracksElapsed(t *testing.T) {
	a := Now()
	time.Sleep(20 * time.Millisecond)
	b := Now()
	if d := time.Duration(b - a); d < 20*time.Millisecond || d > 5*time.Second {
		t.Fatalf("monotonic delta %v for a 20ms sleep", d)
	}
	if Since(a) < 20*time.Millisecond {
		t.Fatalf("Since(%d) = %v", a, Since(a))
	}
}

func TestStartClockAnchorMapsMonotonicDeltaOntoWallTimeline(t *testing.T) {
	wall := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	a := Anchor{Wall: wall, MonoNS: 1_000_000_000, Source: SourceHost}
	if got := a.At(1_003_000_000); !got.Equal(wall.Add(3 * time.Millisecond)) {
		t.Fatalf("At = %v", got)
	}
	if got := a.At(999_000_000); !got.Equal(wall.Add(-time.Millisecond)) {
		t.Fatalf("At before anchor = %v", got)
	}
	// A wall step after anchoring cannot move mapped instants.
	s := Sample()
	m := Now()
	if d := s.At(m).Sub(s.Wall); d < 0 || d > time.Second {
		t.Fatalf("Sample/At drift %v", d)
	}
	if n := NewAnchor(wall); !n.Wall.Equal(wall) || n.MonoNS <= 0 {
		t.Fatalf("NewAnchor = %+v", n)
	}
}

// On Linux the reading is CLOCK_MONOTONIC, shared with other processes: a
// child's reading lies between two parent readings around its lifetime.
func TestStartClockSharedAcrossProcesses(t *testing.T) {
	if os.Getenv("CLOCKMONO_CHILD") == "1" {
		os.Stdout.WriteString(strconv.FormatInt(Now(), 10) + " " + Source() + "\n")
		os.Exit(0)
	}
	if runtime.GOOS != "linux" {
		if Source() != SourceProcess || Comparable(SourceHost) {
			t.Fatalf("non-Linux must fall back to the process clock: %s", Source())
		}
		t.Skip("host-shared CLOCK_MONOTONIC is Linux-only")
	}
	if Source() != SourceHost || !Comparable(SourceHost) || Comparable(SourceProcess) {
		t.Fatalf("Linux source = %s", Source())
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	before := Now()
	cmd := exec.Command(exe, "-test.run=^TestStartClockSharedAcrossProcesses$")
	cmd.Env = append(os.Environ(), "CLOCKMONO_CHILD=1")
	out, err := cmd.Output()
	after := Now()
	if err != nil {
		t.Fatalf("child: %v %s", err, out)
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 || fields[1] != SourceHost {
		t.Fatalf("child output %q", out)
	}
	child, _ := strconv.ParseInt(fields[0], 10, 64)
	if child < before || child > after {
		t.Fatalf("child reading %d outside parent window [%d, %d]", child, before, after)
	}
}
