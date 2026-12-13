//go:build linux

package claude

import (
	"bytes"
	"os"
	"strconv"
)

func processArgs(pid int) []string {
	if pid <= 1 {
		return nil
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil || len(raw) == 0 {
		return nil
	}
	raw = bytes.TrimRight(raw, "\x00")
	var args []string
	for _, part := range bytes.Split(raw, []byte{0}) {
		args = append(args, string(part))
	}
	return args
}
