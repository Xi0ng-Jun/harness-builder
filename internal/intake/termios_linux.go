//go:build linux

package intake

import (
	"os"
	"syscall"
	"unsafe"
)

const (
	tcgets   = syscall.TCGETS
	tcsets   = syscall.TCSETS
	tcflsh   = 0x540B // Linux TCFLSH
	tciflush = 0
)

// ttyReset restores terminal modes if a child exits abnormally or times out
// while raw mode, mouse tracking, bracketed paste, or alt-screen are active.
const ttyReset = "\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?1004l" +
	"\x1b[?2004l\x1b[?2026l\x1b[?1049l\x1b[0m\x1b[?25h\r\n"

// isTTY reports whether fd refers to a terminal device using zero-CGO ioctl.
func isTTY(fd uintptr) bool {
	_, err := getTermios(fd)
	return err == nil
}

func getTermios(fd uintptr) (syscall.Termios, error) {
	var attr syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, tcgets, uintptr(unsafe.Pointer(&attr)))
	if errno != 0 {
		return attr, errno
	}
	return attr, nil
}

func setTermios(fd uintptr, attr syscall.Termios) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, tcsets, uintptr(unsafe.Pointer(&attr)))
	if errno != 0 {
		return errno
	}
	return nil
}

func flushInput(fd uintptr) {
	syscall.Syscall(syscall.SYS_IOCTL, fd, tcflsh, tciflush)
}

func getBlocking(fd uintptr) (bool, bool) {
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETFL, 0)
	if errno != 0 {
		return false, false
	}
	return flags&syscall.O_NONBLOCK == 0, true
}

func setBlocking(fd uintptr, blocking bool) {
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETFL, 0)
	if errno != 0 {
		return
	}
	next := flags
	if blocking {
		next &^= syscall.O_NONBLOCK
	} else {
		next |= syscall.O_NONBLOCK
	}
	if next != flags {
		syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_SETFL, next)
	}
}

type ttyState struct {
	stdinFD   uintptr
	stdoutFD  uintptr
	hasAttrs  bool
	attrs     syscall.Termios
	stdoutTTY bool
	blocking  map[uintptr]bool
	term      string
}

func saveTTY(in, out, errOut *os.File, term string) *ttyState {
	st := &ttyState{
		stdinFD:  in.Fd(),
		stdoutFD: out.Fd(),
		blocking: map[uintptr]bool{},
		term:     term,
	}
	if attr, err := getTermios(in.Fd()); err == nil {
		st.hasAttrs = true
		st.attrs = attr
	}
	st.stdoutTTY = isTTY(out.Fd())
	seen := map[uintptr]bool{}
	for _, f := range []*os.File{in, out, errOut} {
		if f == nil {
			continue
		}
		fd := f.Fd()
		if seen[fd] || !isTTY(fd) {
			continue
		}
		seen[fd] = true
		if b, ok := getBlocking(fd); ok {
			st.blocking[fd] = b
		}
	}
	return st
}

func (st *ttyState) restore(out *os.File, clean bool) {
	if st == nil {
		return
	}
	for fd, blocking := range st.blocking {
		setBlocking(fd, blocking)
	}
	if !clean && st.stdoutTTY && st.term != "dumb" && out != nil {
		_, _ = out.Write([]byte(ttyReset))
	}
	if st.hasAttrs {
		_ = setTermios(st.stdinFD, st.attrs)
		if !clean {
			flushInput(st.stdinFD)
		}
	}
}
