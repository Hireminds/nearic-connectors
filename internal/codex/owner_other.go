//go:build !linux && !darwin

package codex

import (
	"context"
	"errors"
	"io"
)

func OwnerLogin(_ context.Context, _ io.Writer, _ string) error {
	return errors.New("owner login requires a supported installation on Linux or macOS")
}
