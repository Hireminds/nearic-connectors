package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

const (
	continueOperation = "nearic_continue"
	cancelOperation   = "nearic_cancel"
)

// RuntimeProfile namespaces conversations by the same Codex home across
// upgrades, working directories, and CLI and plugin invocations.
func RuntimeProfile() (string, error) {
	profile := os.Getenv("CODEX_HOME")
	if profile == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		profile = filepath.Join(home, ".codex")
	}
	if !filepath.IsAbs(profile) {
		return "", errors.New("Codex profile path must be absolute")
	}
	return filepath.EvalSymlinks(profile)
}

// ServeRuntime exposes only the shared channel operations. Host metadata
// addresses these calls and cannot authorize the signed binding tools.
func ServeRuntime(ctx context.Context, in io.Reader, out io.Writer, version string,
	handle func(context.Context, core.RuntimeRequest) core.RuntimeResult) error {
	profile, err := RuntimeProfile()
	tools := []tool{
		{use, "Connect this chat to a Nearic BOX. Show the selected name and finish. A connection request needs no diagnostic.", schema(nil, "deviceId")},
		{status, "Request a fresh BOX response only for an explicit diagnostic. Supply requestId to read a prior result.", schema(nil, "deviceId", "requestId")},
		{continueOperation, "Continue this chat's saved operation after login, device selection, a timeout or reopening. Omit requestId to resume by conversation.", schema(nil, "deviceId", "requestId")},
		{cancelOperation, "Cancel this chat's waiting operation when the user requests cancellation.", schema(nil, "requestId")},
	}
	return serveTools(ctx, in, out, version, tools, func(ctx context.Context, call rpcRequest) (any, bool) {
		meta := call.Params.Meta
		if err != nil || meta.invalid || meta.OpenCodeSession != "" || !threadID.MatchString(meta.ThreadID) {
			return toolsResult{Outcome: "context_unverified"}, false
		}
		request := core.RuntimeRequest{Platform: "codex", Profile: profile, Conversation: meta.ThreadID}
		switch call.Params.Name {
		case use:
			request.Action = "connect"
		case status:
			request.Action = "ping"
		case continueOperation:
			request.Action = "continue"
		case cancelOperation:
			request.Action = "cancel"
		default:
			return toolsResult{Outcome: "invalid_arguments"}, false
		}
		for name, raw := range call.Params.Arguments {
			var value string
			if json.Unmarshal(raw, &value) != nil || !threadID.MatchString(value) {
				return toolsResult{Outcome: "invalid_arguments"}, false
			}
			switch {
			case name == "deviceId" && call.Params.Name != cancelOperation:
				request.DeviceID = value
			case name == "requestId" && call.Params.Name != use:
				request.RequestID = value
			default:
				return toolsResult{Outcome: "invalid_arguments"}, false
			}
		}
		result := handle(ctx, request)
		outcome, _ := result["outcome"].(string)
		return result, successfulOutcome(outcome) || outcome == "pending" || outcome == "authorization_pending" || outcome == "cancelled"
	})
}
