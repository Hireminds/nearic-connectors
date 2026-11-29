package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
)

var errUnverified = errors.New("context_unverified")

// verifiedOperation is built from a tool call received on a verified host
// channel. Tool arguments can select a BOX or a request, never a conversation.
type verifiedOperation struct {
	thread string
	name   string
	args   map[string]string
}

// serveOperations requires the host adapter to verify and protect this exact
// channel for its lifetime. Metadata on its own cannot admit a channel.
func serveOperations(
	ctx context.Context, in io.Reader, out io.Writer, version string,
	verifyHost func(io.Reader, io.Writer) error,
	execute func(context.Context, verifiedOperation) toolsResult,
) error {
	if verifyHost == nil || execute == nil || verifyHost(in, out) != nil {
		return errUnverified
	}
	return serve(ctx, in, out, version, []tool{
		{prepare, "Prepare a binding for the BOX explicitly selected by the owner. Supply the active binding ID when switching. Show the owner the verification link returned by Nearic.", schema([]string{"deviceId"}, "expectedBindingId")},
		{confirm, "Finalize the intent from this conversation after the user explicitly asks to continue following Nearic browser approval.", schema(nil)},
		{cancel, "Cancel the pending Nearic intent for this conversation when the owner requests cancellation.", schema(nil)},
		{status, "Ask the selected BOX for live status. Supplying a requestId reads only an earlier result for the same BOX and conversation.", schema([]string{"deviceId"}, "requestId")},
	}, func(ctx context.Context, call rpcRequest) toolsResult {
		thread := call.Params.Meta.ThreadID
		if !threadID.MatchString(thread) {
			return toolsResult{Outcome: "context_unverified"}
		}
		args, ok := toolArguments(call)
		if !ok {
			return toolsResult{Outcome: "invalid_arguments"}
		}
		return execute(ctx, verifiedOperation{thread: thread, name: call.Params.Name, args: args})
	})
}

func toolArguments(call rpcRequest) (map[string]string, bool) {
	name := call.Params.Name
	switch name {
	case confirm, cancel:
		return nil, len(call.Params.Arguments) == 0
	case prepare, status:
	default:
		return nil, false
	}
	values := map[string]string{}
	for field, raw := range call.Params.Arguments {
		if field != "deviceId" && !(name == prepare && field == "expectedBindingId") && !(name == status && field == "requestId") {
			return nil, false
		}
		var value string
		if json.Unmarshal(raw, &value) != nil || !threadID.MatchString(value) {
			return nil, false
		}
		values[field] = value
	}
	return values, values["deviceId"] != ""
}
