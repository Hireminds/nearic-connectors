//go:build !linux && !darwin

package codex

import (
	"context"
	"errors"
	"io"
)

func PingLogin(context.Context, io.Writer, string) error {
	return errors.New("ping login requires a supported Linux installation")
}

func OwnerLogin(_ context.Context, _ io.Writer, _ string) error {
	return errors.New("owner login requires a supported installation on Linux or macOS")
}
