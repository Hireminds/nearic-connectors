//go:build linux

package core

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

const (
	wrapIoctlGetTermios = unix.TCGETS
	wrapIoctlSetTermios = unix.TCSETS
	// The Linux poller supports PTY masters, so Close interrupts a blocked read.
	wrapMasterNonblocking = true
)

// openWrapPTY allocates a pseudo-terminal pair through /dev/ptmx without cgo.
func openWrapPTY() (master, slave *os.File, err error) {
	mfd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	fail := func(e error) (*os.File, *os.File, error) {
		_ = unix.Close(mfd)
		return nil, nil, e
	}
	if err := unix.IoctlSetPointerInt(mfd, unix.TIOCSPTLCK, 0); err != nil {
		return fail(err)
	}
	n, err := unix.IoctlGetUint32(mfd, unix.TIOCGPTN)
	if err != nil {
		return fail(err)
	}
	name := "/dev/pts/" + strconv.FormatUint(uint64(n), 10)
	sfd, err := unix.Open(name, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fail(err)
	}
	return wrapMasterFile(mfd, "/dev/ptmx"), os.NewFile(uintptr(sfd), name), nil
}
