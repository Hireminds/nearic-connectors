//go:build !linux

package codex

import "io"

// Host stdio provenance is verified only for the Linux adapter.
func admitAgent(_ string, _ io.Reader, _ io.Writer) (agentHost, operationExecutor) {
	return agentHost{}, nil
}
