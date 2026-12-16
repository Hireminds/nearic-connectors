package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Hireminds/nearic-connectors/internal/core"
	"github.com/Hireminds/nearic-connectors/internal/guidance"
)

const (
	continueOperation = "nearic_continue"
	cancelOperation   = "nearic_cancel"
	sessionStatus     = "nearic_session_status"
	listSessions      = "nearic_sessions"
	disconnect        = "nearic_disconnect"
	logout            = "nearic_logout"
	voiceSettingsTool = "nearic_voice_settings"
)

func evalProfilePath(profile string) (string, error) {
	canonical, err := filepath.EvalSymlinks(profile)
	if err == nil {
		return canonical, nil
	}
	if os.IsNotExist(err) {
		parent, perr := filepath.EvalSymlinks(filepath.Dir(profile))
		if perr == nil {
			return filepath.Join(parent, filepath.Base(profile)), nil
		}
	}
	return "", err
}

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
	return evalProfilePath(profile)
}

// ClaudeRuntimeProfile namespaces Claude Code conversations by CLAUDE_CONFIG_DIR or ~/.claude
// so MCP calls and Bash CLI invocations share the exact same SQLite routes and installation profile.
func ClaudeRuntimeProfile() (string, error) {
	profile := os.Getenv("CLAUDE_CONFIG_DIR")
	if profile == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		profile = filepath.Join(home, ".claude")
	}
	if !filepath.IsAbs(profile) {
		return "", errors.New("Claude profile path must be absolute")
	}
	return evalProfilePath(profile)
}

func parseClaudeNearicContext(raw json.RawMessage) (string, bool) {
	var ctxObj struct {
		Source    string `json:"source"`
		SessionID string `json:"sessionId"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&ctxObj) != nil || dec.Decode(new(any)) != io.EOF {
		return "", false
	}
	if ctxObj.Source != "claude-code" || !core.ValidClaudeConversationID(ctxObj.SessionID) {
		return "", false
	}
	return ctxObj.SessionID, true
}

// ServeRuntime exposes only the shared channel operations across local stdio MCP hosts
// (Codex via _meta.threadId and Claude Code via PreToolUse nearicContext).
func ServeRuntime(ctx context.Context, in io.Reader, out io.Writer, version string,
	handle func(context.Context, core.RuntimeRequest) core.RuntimeResult) error {
	return ServeRuntimeWithChannel(ctx, in, out, version, handle, nil)
}

// ServeRuntimeWithChannel is ServeRuntime with an optional push channel that learns each
// verified Claude conversation and is closed when stdio ends.
func ServeRuntimeWithChannel(ctx context.Context, in io.Reader, out io.Writer, version string,
	handle func(context.Context, core.RuntimeRequest) core.RuntimeResult, host ChannelHost) error {
	if host != nil {
		defer host.Close()
	}
	profile, err := RuntimeProfile()
	type operation struct {
		name, action, description string
		fields                    []string
	}
	operations := []operation{
		{use, "connect", "Connect this chat to a BOX. Suggest a short topic title (up to 80 characters) in the user’s language. On authorization_pending immediately offer sign-in with the returned link, code, installation ID and fingerprint, then resume with nearic_continue. Omit session unless the user selects a Nearic session. For a transfer show the session, BOX name and deviceId. Moving disconnects the previous conversation and replaces the current choice. Only with consent repeat with that session, deviceId and its exact transfer challenge.", []string{"deviceId", "session", "transfer", "title"}},
		{"nearic_ask", "ask", "Ask the owner an ordinary question in this connected conversation. Pass question to open it. On opened or sending the answer comes back as a user message in this chat. Do not poll. Only on pending use the returned requestId to read the answer. A retry with the same requestId and question must not open a duplicate. Never ask for secrets or system approval.", []string{"question", "requestId"}},
		{status, "ping", "Request a fresh BOX response only for an explicit diagnostic. Supply requestId to read a prior result. If a fresh ping returns authentication_required or connect_required, start nearic_use here and guide sign-in if needed. Ping once after connecting to the requested BOX.", []string{"deviceId", "requestId"}},
		{continueOperation, "continue", "Continue this chat's saved operation after login, device selection, a timeout or reopening. Omit requestId to resume by conversation.", []string{"deviceId", "requestId"}},
		{cancelOperation, "cancel", "Cancel this chat's waiting operation when the user requests cancellation.", []string{"requestId"}},
		{sessionStatus, "status", "Show sign-in, active session, BOX and recovery for this chat without pinging. If signedIn is false, offer sign-in and connection via nearic_use. Wait for consent.", nil},
		{listSessions, "sessions", "List Nearic sessions. active marks this chat, voiceActive marks the BOX voice recipient. If signedIn is false, offer sign-in and connection via nearic_use. Wait for consent.", nil},
		{disconnect, "disconnect", "Disconnect this chat only when requested. Keep profile access.", nil},
		{logout, "logout", "Sign out the whole installation profile, affecting all conversations. Use only at the user's explicit request.", nil},
		{voiceSettingsTool, "voiceSettings", "Read or change voice channel settings for this session and BOX (voiceProgress: off/auto/all, midWorkPolicy: steer/queue/interrupt, wakeWordId: nearic/claw/claude/codex/tamagent). Call ONLY when requested to inspect or change voice settings.", []string{"deviceId", "voiceProgress", "midWorkPolicy", "wakeWordId"}},
	}
	var tools []tool
	byName := make(map[string]operation)
	for _, op := range operations {
		input := schema(nil, op.fields...)
		if op.action == "ask" {
			input["properties"].(map[string]any)["question"] = questionSchema()
		}
		tools = append(tools, tool{op.name, op.description, input})
		byName[op.name] = op
	}
	return serveToolsHost(ctx, in, out, version, tools, func(ctx context.Context, call rpcRequest) (any, bool) {
		meta := call.Params.Meta
		rawNearicCtx, hasNearicCtx := call.Params.Arguments["nearicContext"]
		var request core.RuntimeRequest
		if hasNearicCtx {
			if meta.invalid || meta.ThreadID != "" || meta.OpenCodeSession != "" {
				return toolsResult{Outcome: "context_unverified"}, false
			}
			claudeSessionID, ok := parseClaudeNearicContext(rawNearicCtx)
			if !ok {
				return toolsResult{Outcome: "context_unverified"}, false
			}
			claudeProfile, cerr := ClaudeRuntimeProfile()
			if cerr != nil {
				return toolsResult{Outcome: "context_unverified"}, false
			}
			op, ok := byName[call.Params.Name]
			if !ok {
				return toolsResult{Outcome: "invalid_arguments"}, false
			}
			request = core.RuntimeRequest{Platform: "claude", Profile: claudeProfile, Conversation: claudeSessionID, Action: op.action}
			if host != nil {
				host.ObserveConversation("claude", claudeSessionID)
			}
		} else {
			if err != nil || meta.invalid || meta.OpenCodeSession != "" || !threadID.MatchString(meta.ThreadID) {
				return toolsResult{Outcome: "context_unverified"}, false
			}
			op, ok := byName[call.Params.Name]
			if !ok {
				return toolsResult{Outcome: "invalid_arguments"}, false
			}
			request = core.RuntimeRequest{Platform: "codex", Profile: profile, Conversation: meta.ThreadID, Action: op.action}
		}
		op := byName[call.Params.Name]
		for name, raw := range call.Params.Arguments {
			if name == "nearicContext" {
				continue
			}
			if request.Action == "ask" && name == "question" {
				q, err := core.ParseQuestion(raw)
				if err != nil {
					return toolsResult{Outcome: "invalid_arguments"}, false
				}
				request.Question = q
				continue
			}
			var value string
			if !slices.Contains(op.fields, name) || json.Unmarshal(raw, &value) != nil || value == "" || strings.TrimSpace(value) != value {
				return toolsResult{Outcome: "invalid_arguments"}, false
			}
			if (name == "deviceId" || name == "requestId") && !threadID.MatchString(value) {
				return toolsResult{Outcome: "invalid_arguments"}, false
			}
			switch name {
			case "deviceId":
				request.DeviceID = value
			case "requestId":
				request.RequestID = value
			case "title":
				request.Title = value
			case "session":
				request.Session = value
			case "transfer":
				request.Transfer = value
			case "voiceProgress":
				request.VoiceProgress = value
			case "midWorkPolicy":
				request.MidWorkPolicy = value
			case "wakeWordId":
				request.WakeWordID = value
			}
		}
		if request.Action == "ask" && request.Question == nil {
			if request.RequestID == "" {
				return toolsResult{Outcome: "invalid_arguments"}, false
			}
			request.Action = "askResult"
		}
		if request.Transfer != "" && request.Session == "" {
			return toolsResult{Outcome: "invalid_arguments"}, false
		}
		result := guidance.Native(request, handle(ctx, request))
		outcome, _ := result["outcome"].(string)
		switch outcome {
		case "opened", "sending", "accepted", "answered", "expired", "closed", "pending", "authorization_pending", "cancelled", "transfer_required", "status", "sessions", "disconnected", "logged_out", "voice_settings":
			return result, true
		default:
			return result, successfulOutcome(outcome)
		}
	}, host)
}

func questionSchema() map[string]any {
	q := schema([]string{"title"}, "context")
	fields := q["properties"].(map[string]any)
	fields["allowText"] = map[string]any{"type": "boolean", "default": true}
	fields["multiple"] = map[string]string{"type": "boolean"}
	fields["options"] = map[string]any{"type": "array", "maxItems": 24, "items": schema([]string{"id", "label"}, "description")}
	return q
}
