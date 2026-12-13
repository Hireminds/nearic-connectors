// Package codex adapts the common Nearic connector to a local stdio MCP host.
package codex

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"regexp"
	"sync"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

var threadID = regexp.MustCompile(`^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$`)

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string
	Params struct {
		ProtocolVersion string
		Name            string
		Arguments       map[string]json.RawMessage
		Meta            hostMetadata `json:"_meta"`
		ClientInfo      struct {
			Name string `json:"name"`
		} `json:"clientInfo"`
	}
}

// ChannelHost is an optional host-specific push channel (Claude Code
// notifications/claude/channel) that shares the serialized MCP stdout.
type ChannelHost interface {
	// Initialize returns experimental capabilities and server instructions for the
	// connecting client, or nothing to keep the initialize result unchanged. notify
	// writes one JSON-RPC notification line serialized with every reply.
	Initialize(clientName string, notify func(method string, params any) error) (experimental map[string]any, instructions string)
	// ObserveConversation reports the verified host conversation of a tool call.
	ObserveConversation(platform, conversation string)
	Close() error
}

// A malformed host field denies this call but must still produce an MCP
// reply so the waiting conversation can see context_unverified.
type hostMetadata struct {
	ThreadID, OpenCodeSession string
	invalid                   bool
}

func (m *hostMetadata) UnmarshalJSON(data []byte) error {
	if string(bytes.TrimSpace(data)) == "null" {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		m.invalid = true
		return nil
	}
	for key, raw := range fields {
		var field *string
		switch key {
		case "threadId":
			field = &m.ThreadID
		case "ai.opencode/sessionID":
			field = &m.OpenCodeSession
		default:
			continue
		}
		if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, field) != nil {
			m.invalid = true
		}
	}
	return nil
}

type toolsResult struct {
	ChannelID       string               `json:"channelId,omitempty"`
	Device          *core.ChannelDevice  `json:"device,omitempty"`
	Devices         []core.ChannelDevice `json:"devices,omitempty"`
	Outcome         string               `json:"outcome"`
	Message         string               `json:"message,omitempty"`
	RequestID       string               `json:"requestId,omitempty"`
	BindingID       string               `json:"bindingId,omitempty"`
	FirmwareVersion string               `json:"firmwareVersion,omitempty"`
	UptimeMS        *uint64              `json:"uptimeMs,omitempty"`
	ContextDigest   string               `json:"contextDigest,omitempty"`
}

const (
	use     = "nearic_use"
	probe   = "nearic_check_context"
	prepare = "nearic_prepare_bind"
	confirm = "nearic_confirm_bind"
	cancel  = "nearic_cancel_bind"
	status  = "nearic_status"
)

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"inputSchema"`
}

func schema(required []string, optional ...string) map[string]any {
	properties := map[string]any{}
	for _, name := range append(append([]string(nil), required...), optional...) {
		properties[name] = map[string]string{"type": "string"}
	}
	result := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		result["required"] = required
	}
	return result
}

// ServeDesktopProbe checks the presence and shape of host metadata without
// exposing the address, opening an installation or authorizing any operation.
func ServeDesktopProbe(ctx context.Context, in io.Reader, out io.Writer, version string) error {
	return serve(ctx, in, out, version, []tool{
		{probe, "Check whether local Codex supplies conversation metadata. This diagnostic cannot authorize a Nearic operation.", schema(nil, "challenge")},
	}, desktopProbe)
}

var probeChallenge = regexp.MustCompile(`^[0-9a-f]{32}$`)

func desktopProbe(_ context.Context, call rpcRequest) toolsResult {
	result := toolsResult{Outcome: "context_unverified", Message: "Codex conversation metadata absent or invalid."}
	thread := call.Params.Meta.ThreadID
	if call.Params.Name != probe || len(call.Params.Arguments) > 1 || call.Params.Meta.invalid || !threadID.MatchString(thread) {
		return result
	}
	if len(call.Params.Arguments) != 0 {
		var challenge string
		if json.Unmarshal(call.Params.Arguments["challenge"], &challenge) != nil || !probeChallenge.MatchString(challenge) {
			return result
		}
		hash := sha256.Sum256([]byte(challenge + ":" + thread))
		result.ContextDigest = hex.EncodeToString(hash[:])
	}
	result.Message = "Codex conversation metadata received. Protected Desktop launch still requires verification."
	return result
}

func serve(ctx context.Context, in io.Reader, out io.Writer, version string, tools []tool, callTool func(context.Context, rpcRequest) toolsResult) error {
	return serveTools(ctx, in, out, version, tools, func(ctx context.Context, call rpcRequest) (any, bool) {
		result := callTool(ctx, call)
		return result, successfulOutcome(result.Outcome)
	})
}

func serveTools(ctx context.Context, in io.Reader, out io.Writer, version string, tools []tool, callTool func(context.Context, rpcRequest) (any, bool)) error {
	return serveToolsHost(ctx, in, out, version, tools, callTool, nil)
}

func serveToolsHost(ctx context.Context, in io.Reader, out io.Writer, version string, tools []tool, callTool func(context.Context, rpcRequest) (any, bool), host ChannelHost) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if stream, ok := in.(io.ReadCloser); ok {
		// Release input on cancellation when its reader supports interrupting
		// a blocked read. Inherited OS descriptors do not always support it.
		stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
		defer stop()
	}
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4096), 256<<10)
	requests := make(chan rpcRequest)
	go func() {
		defer close(requests)
		for ctx.Err() == nil && scanner.Scan() {
			var call rpcRequest
			if json.Unmarshal(scanner.Bytes(), &call) != nil || len(call.ID) == 0 || string(call.ID) == "null" {
				continue
			}
			select {
			case requests <- call:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			cancel(err)
		}
	}()
	// Replies and asynchronous notifications share one encoder; each Encode is a single
	// newline-terminated Write under the mutex, so lines never interleave.
	encoder := json.NewEncoder(out)
	var output sync.Mutex
	outputClosed := false
	write := func(reply map[string]any) {
		output.Lock()
		defer output.Unlock()
		if ctx.Err() == nil && !outputClosed {
			if err := encoder.Encode(reply); err != nil {
				cancel(err)
			}
		}
	}
	notify := func(method string, params any) error {
		output.Lock()
		defer output.Unlock()
		if outputClosed {
			return io.ErrClosedPipe
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": method, "params": params}); err != nil {
			cancel(err)
			return err
		}
		return nil
	}
	callReply := func(call rpcRequest, reply map[string]any) {
		result, success := callTool(ctx, call)
		payload, err := json.Marshal(result)
		if err != nil {
			cancel(err)
			return
		}
		reply["result"] = map[string]any{
			"content": []map[string]string{{"type": "text", "text": string(payload)}},
			"isError": !success,
		}
		write(reply)
	}
	// An accepted ping can wait for its BOX while other conversations use
	// the same host stream. Bound outstanding pings and serialize only writes.
	var pending sync.WaitGroup
	statusSlots := make(chan struct{}, 8)
readRequests:
	for ctx.Err() == nil {
		var call rpcRequest
		select {
		case <-ctx.Done():
			break readRequests
		case next, ok := <-requests:
			if !ok {
				break readRequests
			}
			call = next
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": call.ID}
		switch call.Method {
		case "initialize":
			protocol := "2025-11-25"
			switch call.Params.ProtocolVersion {
			case "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05":
				protocol = call.Params.ProtocolVersion
			}
			capabilities := map[string]any{"tools": map[string]any{}}
			result := map[string]any{"protocolVersion": protocol, "capabilities": capabilities, "serverInfo": map[string]string{"name": "nearic", "version": version}}
			if host != nil {
				experimental, instructions := host.Initialize(call.Params.ClientInfo.Name, notify)
				if len(experimental) > 0 {
					capabilities["experimental"] = experimental
				}
				if instructions != "" {
					result["instructions"] = instructions
				}
			}
			reply["result"] = result
		case "ping":
			reply["result"] = map[string]any{}
		case "tools/list":
			reply["result"] = map[string]any{"tools": tools}
		case "tools/call":
			if call.Params.Name != status && call.Params.Name != continueOperation {
				callReply(call, reply)
				continue
			}
			select {
			case statusSlots <- struct{}{}:
			case <-ctx.Done():
				break readRequests
			}
			pending.Add(1)
			go func() {
				defer pending.Done()
				defer func() { <-statusSlots }()
				callReply(call, reply)
			}()
			continue
		default:
			reply["error"] = map[string]any{"code": -32601, "message": "Method not found"}
		}
		write(reply)
	}
	pending.Wait()
	output.Lock()
	outputClosed = true
	output.Unlock()
	return context.Cause(ctx)
}

func successfulOutcome(outcome string) bool {
	switch outcome {
	case "ok", "confirmation_pending", "connected", "selection_required", "no_devices":
		return true
	default:
		return false
	}
}
