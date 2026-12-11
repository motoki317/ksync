//go:build unix

package ui

import (
	"os"
	"syscall"
)

// The picker controls this raw terminal FD outside the runtime poller.
// Restore blocking mode on every exit so the parent shell can read stdin.
func pollReader(fd int) (read func([]byte) (int, error), restore func(), err error) {
	if err := syscall.SetNonblock(fd, true); err != nil {
		return nil, nil, err
	}
	read = func(buf []byte) (int, error) {
		n, err := syscall.Read(fd, buf)
		// EAGAIN means no queued key, a zero-byte success means EOF.
		// The picker treats both as empty polls rather than closing on an empty read.
		switch {
		case err == syscall.EAGAIN || err == syscall.EWOULDBLOCK:
			return 0, nil
		case err != nil:
			return 0, err
		default:
			return n, nil
		}
	}
	restore = func() { _ = syscall.SetNonblock(fd, false) }
	return read, restore, nil
}

// A terminal FD that rejects deadlines needs a nonblocking drain. The runtime poller
// does not manage this FD. Restore blocking mode for subsequent reads.
func drainTTY(in *os.File) {
	fd := int(in.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		return
	}
	defer func() { _ = syscall.SetNonblock(fd, false) }()
	buf := make([]byte, 256)
	for {
		n, err := syscall.Read(fd, buf)
		if n <= 0 || err != nil {
			return
		}
	}
}
