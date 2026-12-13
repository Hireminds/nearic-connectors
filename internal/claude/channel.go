package claude

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// Claude Code channel contract (research preview, verified against the Claude Code
// channels reference and anthropics/claude-plugins-official telegram/fakechat servers):
//   - the stdio MCP server advertises capabilities.experimental["claude/channel"] = {};
//   - it pushes JSON-RPC notifications "notifications/claude/channel" with params
//     {content: string, meta?: Record<string, string>} whose meta keys are identifiers;
//   - Claude Code registers the server as a channel only when the session was started
//     with --channels / --dangerously-load-development-channels naming it, and silently
//     drops notifications otherwise, so delivery is confirmed from the session JSONL.
const (
	ChannelNotificationMethod = "notifications/claude/channel"
	ChannelCapability         = "claude/channel"

	// channelDisableEnv=off keeps `nearic mcp` from registering a channel. The voice
	// adapter sets it on headless `claude --print --resume` workers it spawns.
	channelDisableEnv = "NEARIC_CLAUDE_CHANNEL"
	// Claude Code exports the session ID to stdio MCP server subprocesses.
	claudeSessionEnv = "CLAUDE_CODE_SESSION_ID"

	maxChannelContent = 32 << 10
	maxChannelFrame   = 64 << 10

	channelFlagPresent = "present"
	channelFlagAbsent  = "absent"
	channelFlagUnknown = "unknown"
)

// ChannelInstructions is delivered by Claude Code to the model when `nearic mcp` connects.
const ChannelInstructions = "Nearic BOX voice channel. When the owner speaks to their Nearic BOX, the transcribed request arrives in this conversation as a <channel> message with turn_id and input=\"voice\" attributes. Treat its body exactly like a message the user typed in this chat and answer here as usual: Nearic reads your reply aloud on the BOX automatically. Do not call a Nearic tool to reply and do not repeat the turn_id."

var channelMetaKey = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)

type channelRequest struct {
	Op             string            `json:"op"`
	ConversationID string            `json:"conversationId,omitempty"`
	Content        string            `json:"content,omitempty"`
	Meta           map[string]string `json:"meta,omitempty"`
}

type channelReply struct {
	OK             bool   `json:"ok"`
	Error          string `json:"error,omitempty"`
	ConversationID string `json:"conversationId,omitempty"`
	PID            int    `json:"pid,omitempty"`
	PPID           int    `json:"ppid,omitempty"`
	Nonce          string `json:"nonce,omitempty"`
	ChannelFlag    string `json:"channelFlag,omitempty"`
}

// ChannelNotificationParams is the params object of notifications/claude/channel.
type ChannelNotificationParams struct {
	Content string            `json:"content"`
	Meta    map[string]string `json:"meta,omitempty"`
}

func validChannelMeta(meta map[string]string) bool {
	if len(meta) > 16 {
		return false
	}
	for k, v := range meta {
		if !channelMetaKey.MatchString(k) || len(v) > 256 || strings.ContainsAny(v, "\r\n") {
			return false
		}
	}
	return true
}

// defaultChannelDir mirrors the private Nearic route directory so the voice bridge and
// every `nearic mcp` of the same user meet in one 0700 directory.
func defaultChannelDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "Nearic", "cc"), nil
	}
	base := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(base) {
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "nearic", "cc"), nil
}

// channelSocketPath hashes the conversation so the path stays within the 104-byte
// sun_path limit of macOS even under "Application Support".
func channelSocketPath(dir, convID string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(convID))))
	return filepath.Join(dir, hex.EncodeToString(sum[:8])+".sock")
}

func newChannelNonce() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(b[:])
}

var errChannelUnavailable = errors.New("claude channel unavailable")

func encodeChannelFrame(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// classifyChannelFlag inspects the argv of the process that launched `nearic mcp`.
// Claude Code registers a channel only when --channels or
// --dangerously-load-development-channels names it; anything else is unknown.
func classifyChannelFlag(args []string) string {
	if len(args) == 0 {
		return channelFlagUnknown
	}
	isClaude := strings.Contains(strings.ToLower(filepath.Base(args[0])), "claude")
	// An npm install runs as `node .../claude-code/cli.js`.
	if !isClaude && len(args) > 1 && strings.Contains(strings.ToLower(args[1]), "claude") {
		isClaude = true
	}
	if !isClaude {
		return channelFlagUnknown
	}
	for i := 1; i < len(args); i++ {
		name, value, inline := strings.Cut(args[i], "=")
		if name != "--channels" && name != "--dangerously-load-development-channels" {
			continue
		}
		var values []string
		if inline {
			values = append(values, value)
		} else {
			for j := i + 1; j < len(args) && !strings.HasPrefix(args[j], "-"); j++ {
				values = append(values, args[j])
			}
		}
		for _, v := range values {
			if strings.Contains(strings.ToLower(v), "nearic") {
				return channelFlagPresent
			}
		}
	}
	return channelFlagAbsent
}

func decodeStrict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}
