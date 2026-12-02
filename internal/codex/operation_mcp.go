package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

var errUnverified = errors.New("context_unverified")

// verifiedOperation is built from a tool call received on a verified host
// channel. Tool arguments can select a BOX or a request, never a conversation.
type verifiedOperation struct {
	thread       string
	namespace    string
	name         string
	args         map[string]string
	legacyStatus bool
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
		channelTool(),
		{prepare, "Prepare a binding for the BOX explicitly selected by the owner. Supply the active binding ID when switching. Show the owner the verification link returned by Nearic.", schema([]string{"deviceId"}, "expectedBindingId")},
		{confirm, "Finalize the intent from this conversation after the user explicitly asks to continue following Nearic browser approval.", schema(nil)},
		{cancel, "Cancel the pending Nearic intent for this conversation when the owner requests cancellation.", schema(nil)},
		statusTool(),
	}, func(ctx context.Context, call rpcRequest) toolsResult {
		thread := call.Params.Meta.ThreadID
		if call.Params.Meta.invalid || !threadID.MatchString(thread) {
			return toolsResult{Outcome: "context_unverified"}
		}
		args, ok := toolArguments(call)
		if !ok {
			return toolsResult{Outcome: "invalid_arguments"}
		}
		return execute(ctx, verifiedOperation{thread: thread, name: call.Params.Name, args: args, legacyStatus: call.Params.Name == status})
	})
}

func toolArguments(call rpcRequest) (map[string]string, bool) {
	name := call.Params.Name
	switch name {
	case confirm, cancel:
		return nil, len(call.Params.Arguments) == 0
	case use, prepare, status:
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
	return values, name != prepare || values["deviceId"] != ""
}

func channelTool() tool {
	return tool{use, "Connect this conversation to your Nearic BOX. Start without arguments. If several devices are available, ask the owner to choose and pass the returned deviceId.", schema(nil, "deviceId")}
}

func statusTool() tool {
	return tool{status, "Ask your Nearic BOX for live status in this conversation. Pass deviceId if a selection is required, or requestId to read this conversation's earlier result.", schema(nil, "deviceId", "requestId")}
}

// A host using ACP supplies a separate stdio endpoint for each conversation.
// The session reference comes from its launch configuration, outside model input.
func serveSessionChannel(ctx context.Context, in io.Reader, out io.Writer, version, namespace, session string,
	execute func(context.Context, verifiedOperation) toolsResult,
) error {
	if strings.TrimSpace(namespace) == "" || strings.ContainsRune(namespace, 0) || strings.TrimSpace(session) == "" || len(namespace) > 256 || len(session) > 4096 {
		return errors.New("provide a host namespace and a persistent session reference for this MCP process")
	}
	return serve(ctx, in, out, version, []tool{channelTool(), statusTool()}, func(ctx context.Context, call rpcRequest) toolsResult {
		if call.Params.Name != use && call.Params.Name != status {
			return toolsResult{Outcome: "invalid_arguments"}
		}
		if call.Params.Meta.invalid {
			return toolsResult{Outcome: "context_unverified"}
		}
		if id := call.Params.Meta.ThreadID; id != "" && id != session {
			return toolsResult{Outcome: "context_unverified"}
		}
		if id := call.Params.Meta.OpenCodeSession; id != "" && id != session {
			return toolsResult{Outcome: "context_unverified"}
		}
		args, ok := toolArguments(call)
		if !ok {
			return toolsResult{Outcome: "invalid_arguments"}
		}
		return execute(ctx, verifiedOperation{thread: session, namespace: namespace, name: call.Params.Name, args: args})
	})
}
