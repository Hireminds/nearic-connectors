//go:build !linux

package codex

import (
	"context"
	"errors"
	"io"
)

func RunSSH(_ context.Context, _ io.Reader, _, _ io.Writer, _ string, _ []string) error {
	return errors.New("context_unverified: the protected SSH launcher requires Linux")
}
