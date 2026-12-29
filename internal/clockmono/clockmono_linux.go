//go:build linux

package clockmono

import (
	"syscall"
	"unsafe"
)

const clockMonotonic = 1 // CLOCK_MONOTONIC

// hostNow reads CLOCK_MONOTONIC through clock_gettime(2). It needs no cgo,
// so it works with CGO_ENABLED=0 builds.
func hostNow() (int64, bool) {
	var ts syscall.Timespec
	if _, _, errno := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, clockMonotonic, uintptr(unsafe.Pointer(&ts)), 0); errno != 0 {
		return 0, false
	}
	return ts.Nano(), true
}
