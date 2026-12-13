//go:build darwin

package core

import (
	"bytes"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	wrapIoctlGetTermios = unix.TIOCGETA
	wrapIoctlSetTermios = unix.TIOCSETA
	// Keep the master blocking on macOS: kqueue support for PTY devices is unreliable there.
	wrapMasterNonblocking = false
)

// openWrapPTY allocates a pseudo-terminal pair through /dev/ptmx without cgo, mirroring
// posix_openpt + grantpt + unlockpt + ptsname.
func openWrapPTY() (master, slave *os.File, err error) {
	mfd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	fail := func(e error) (*os.File, *os.File, error) {
		_ = unix.Close(mfd)
		return nil, nil, e
	}
	if err := wrapIoctl(mfd, unix.TIOCPTYGRANT, 0); err != nil {
		return fail(err)
	}
	if err := wrapIoctl(mfd, unix.TIOCPTYUNLK, 0); err != nil {
		return fail(err)
	}
	var buf [128]byte // TIOCPTYGNAME fills a 128-byte device path.
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(mfd), uintptr(unix.TIOCPTYGNAME), uintptr(unsafe.Pointer(&buf[0]))); errno != 0 {
		return fail(errno)
	}
	name := string(buf[:bytes.IndexByte(append(buf[:], 0), 0)])
	sfd, err := unix.Open(name, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fail(err)
	}
	return wrapMasterFile(mfd, "/dev/ptmx"), os.NewFile(uintptr(sfd), name), nil
}

func wrapIoctl(fd int, req uint, arg uintptr) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(req), arg); errno != 0 {
		return errno
	}
	return nil
}
