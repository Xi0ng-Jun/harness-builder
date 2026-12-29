// Package clockmono reads a monotonic clock that is shared by every process
// on the host (Linux CLOCK_MONOTONIC, which containers without a time
// namespace share too), and maps its readings onto one wall-clock timeline
// through an Anchor. Measuring start skew as a monotonic delta keeps it
// immune to wall-clock steps (NTP, manual changes) between two samples.
//
// Where no host-shared monotonic clock is available, Now falls back to a
// process-local monotonic reading and Source reports "process_monotonic";
// such readings are only comparable within one process, so callers must not
// map another process's reading through their own Anchor (see Comparable).
package clockmono

import "time"

// Clock sources recorded next to a reading.
const (
	SourceHost    = "clock_monotonic"   // host-wide CLOCK_MONOTONIC
	SourceProcess = "process_monotonic" // fallback: process-local only
)

// processBase anchors the fallback reading.
var processBase = time.Now()

func processNow() int64 { return int64(time.Since(processBase)) }

// Now returns the current monotonic reading in nanoseconds.
func Now() int64 {
	if ns, ok := hostNow(); ok {
		return ns
	}
	return processNow()
}

// Source names the clock Now reads.
func Source() string {
	if _, ok := hostNow(); ok {
		return SourceHost
	}
	return SourceProcess
}

// Comparable reports whether a reading taken in another process with the
// given source can be placed on this process's timeline.
func Comparable(source string) bool {
	return source == SourceHost && Source() == SourceHost
}

// Anchor pairs a wall-clock instant with the monotonic reading taken at the
// same moment, defining one shared timeline.
type Anchor struct {
	Wall   time.Time `json:"wall"`
	MonoNS int64     `json:"mono_ns"`
	Source string    `json:"source"`
}

// Sample takes an anchor now. The wall reading is stripped of Go's
// process-local monotonic component so At never mixes two clocks.
func Sample() Anchor {
	mono := Now()
	return Anchor{Wall: time.Now().Round(0), MonoNS: mono, Source: Source()}
}

// NewAnchor pins a caller-supplied wall instant (for example an injected
// test clock) to the current monotonic reading.
func NewAnchor(wall time.Time) Anchor {
	return Anchor{Wall: wall.Round(0), MonoNS: Now(), Source: Source()}
}

// At maps a monotonic reading onto the anchor's wall timeline.
func (a Anchor) At(monoNS int64) time.Time {
	return a.Wall.Add(time.Duration(monoNS - a.MonoNS))
}

// Since is the monotonic duration elapsed from reading monoNS until now.
func Since(monoNS int64) time.Duration { return time.Duration(Now() - monoNS) }
