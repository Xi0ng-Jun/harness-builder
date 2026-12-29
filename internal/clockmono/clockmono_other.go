//go:build !linux

package clockmono

// hostNow reports no host-shared monotonic clock off Linux; Now falls back
// to the process-local reading.
func hostNow() (int64, bool) { return 0, false }
