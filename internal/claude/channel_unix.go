//go:build linux || darwin

package claude

import (
	"errors"
	"os"
	"syscall"
)

var errUnsafeChannelDir = errors.New("unsafe Nearic channel directory")

// ensurePrivateChannelDir creates the rendezvous directory as 0700 and refuses a
// directory owned by another user or replaced by a symlink.
func ensurePrivateChannelDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || stat.Uid != uint32(os.Geteuid()) {
		return errUnsafeChannelDir
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// checkPrivateChannelDir verifies, without creating anything, that only the current
// user can place a socket into dir.
func checkPrivateChannelDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0o077 != 0 {
		return errUnsafeChannelDir
	}
	return nil
}

func ownedSocket(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode()&os.ModeSocket != 0 && stat.Uid == uint32(os.Geteuid())
}

func parentChannelFlag() string {
	return classifyChannelFlag(processArgs(os.Getppid()))
}
