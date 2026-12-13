//go:build !linux && !darwin

package claude

import (
	"errors"
	"os"
)

var errUnsafeChannelDir = errors.New("Nearic channel requires Linux or macOS")

func ensurePrivateChannelDir(string) error { return errUnsafeChannelDir }
func checkPrivateChannelDir(string) error  { return errUnsafeChannelDir }
func ownedSocket(os.FileInfo) bool         { return false }
func parentChannelFlag() string            { return channelFlagUnknown }
