package codex

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
)

// A private installation chooses the platform and the stable host profile.
// Model arguments, MCP initialization and shell variables cannot choose them.
type agentHost struct {
	Platform         string `json:"platform"`
	Executable       string `json:"executable"`
	Profile          string `json:"profile,omitempty"`
	ProfileDirectory string `json:"profileDirectory,omitempty"`
}

func (host agentHost) namespace() string {
	if host.Platform == "codex" && host.ProfileDirectory == "" {
		return ""
	}
	scope := host.ProfileDirectory
	if host.Platform == "opencode" {
		scope = host.Profile
	}
	// Dedicated stdio namespaces arrive via an exec environment, which cannot
	// contain NUL. Retain every existing name and distinguish native addresses.
	return host.Platform + "\x00" + scope
}

var openCodeID = regexp.MustCompile(`^ses_[a-zA-Z0-9_-]{1,128}$`)

func (host agentHost) conversation(call rpcRequest) string {
	meta := call.Params.Meta
	if meta.invalid {
		return ""
	}
	switch host.Platform {
	case "codex":
		if meta.OpenCodeSession == "" && threadID.MatchString(meta.ThreadID) {
			return meta.ThreadID
		}
	case "opencode":
		if meta.ThreadID == "" && openCodeID.MatchString(meta.OpenCodeSession) {
			return meta.OpenCodeSession
		}
	}
	return ""
}

type operationExecutor func(context.Context, verifiedOperation) toolsResult

func serveAgent(ctx context.Context, in io.Reader, out io.Writer, version string, host agentHost, execute operationExecutor) error {
	return serve(ctx, in, out, version, []tool{channelTool(), statusTool()}, func(ctx context.Context, call rpcRequest) toolsResult {
		address := host.conversation(call)
		if execute == nil || address == "" {
			return toolsResult{Outcome: "context_unverified"}
		}
		if call.Params.Name != use && call.Params.Name != status {
			return toolsResult{Outcome: "invalid_arguments"}
		}
		args, ok := toolArguments(call)
		if !ok {
			return toolsResult{Outcome: "invalid_arguments"}
		}
		return execute(ctx, verifiedOperation{namespace: host.namespace(), thread: address, name: call.Params.Name, args: args})
	})
}

// A shell can only describe what it attempted. The issued value grants no
// permission and contains no address. The matching host tool completion carries
// both command and result on the same authenticated hook stream.
type shellReceipt struct {
	Outcome   string `json:"outcome"`
	Operation string `json:"operation"`
	DeviceID  string `json:"deviceId,omitempty"`
	Receipt   string `json:"receipt"`
}

func shellProbe(out io.Writer, operation, device string) error {
	if device != "" && !threadID.MatchString(device) {
		return json.NewEncoder(out).Encode(toolsResult{Outcome: "invalid_arguments"})
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(shellReceipt{Outcome: "context_unverified", Operation: operation, DeviceID: device, Receipt: hex.EncodeToString(nonce[:])})
}

var nearicCommand = regexp.MustCompile(`^nearic (init|ping)(?: --device ([a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}))?$`)

func claudeCompletion(ctx context.Context, in io.Reader, out io.Writer, host agentHost, execute operationExecutor) error {
	var event struct {
		Event   string `json:"hook_event_name"`
		Session string `json:"session_id"`
		Tool    string `json:"tool_name"`
		CallID  string `json:"tool_use_id"`
		Input   struct {
			Command     string `json:"command"`
			Background  bool   `json:"run_in_background"`
			Unsandboxed bool   `json:"dangerouslyDisableSandbox"`
		} `json:"tool_input"`
		Output struct {
			Stdout      string `json:"stdout"`
			Stderr      string `json:"stderr"`
			Interrupted bool   `json:"interrupted"`
			Image       bool   `json:"isImage"`
		} `json:"tool_response"`
	}
	if host.Platform != "claude" || execute == nil {
		return errUnverified
	}
	// An unrelated Bash call can have arbitrarily large output. Ignore it.
	decoder := json.NewDecoder(io.LimitReader(in, 64<<10))
	if decoder.Decode(&event) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil
	}
	match := nearicCommand.FindStringSubmatch(event.Input.Command)
	if len(match) == 0 || event.Event != "PostToolUse" || event.Tool != "Bash" || event.CallID == "" ||
		!threadID.MatchString(event.Session) || event.Input.Background || event.Input.Unsandboxed || event.Output.Interrupted ||
		event.Output.Image || event.Output.Stderr != "" {
		return nil
	}
	var receipt shellReceipt
	d := json.NewDecoder(strings.NewReader(event.Output.Stdout))
	d.DisallowUnknownFields()
	if d.Decode(&receipt) != nil || d.Decode(new(any)) != io.EOF || receipt.Outcome != "context_unverified" ||
		receipt.Operation != match[1] || receipt.DeviceID != match[2] || !probeChallenge.MatchString(receipt.Receipt) {
		return nil
	}
	action := use
	if match[1] == "ping" {
		action = status
	}
	args := map[string]string{}
	if match[2] != "" {
		args["deviceId"] = match[2]
	}
	result := execute(ctx, verifiedOperation{thread: event.Session, namespace: host.namespace(), name: action, args: args})
	payload, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PostToolUse", "updatedToolOutput": map[string]any{
			"stdout": string(payload), "stderr": "", "isImage": false, "interrupted": false,
		},
	}})
}

func RunAgent(ctx context.Context, in io.Reader, out io.Writer, version string, args []string) error {
	if len(args) < 2 || len(args) > 3 {
		return errors.New("provide an installation and an optional BOX device ID")
	}
	switch args[0] {
	case "chat-init", "chat-ping":
		device := ""
		if len(args) == 3 {
			device = args[2]
		}
		return shellProbe(out, strings.TrimPrefix(args[0], "chat-"), device)
	case "mcp-agent", "claude-post-tool":
		if len(args) != 2 {
			return errors.New("provide only the installation for this host command")
		}
		host, execute := admitAgent(args[1], in, out)
		if args[0] == "claude-post-tool" {
			return claudeCompletion(ctx, in, out, host, execute)
		}
		return serveAgent(ctx, in, out, version, host, execute)
	}
	return errors.New("unknown Nearic host command")
}
