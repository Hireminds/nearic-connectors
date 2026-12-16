package main

import (
	"errors"
	"os"
	"strconv"
	"strings"

	"github.com/Hireminds/nearic-connectors/internal/codex"
	"github.com/Hireminds/nearic-connectors/internal/core"
)

func commandRequest(args []string) (core.RuntimeRequest, error) {
	var q core.RuntimeRequest
	invalid := errors.New("invalid command or options, see nearic --help")
	if len(args) == 0 {
		return q, invalid
	}
	q.Action = args[0]
	switch q.Action {
	case "voice":
		q.Action = "voiceSettings"
	case "connect", "ping", "continue", "cancel", "ask":
	case "status", "sessions", "disconnect", "logout":
		if len(args) != 1 {
			return q, invalid
		}
	default:
		return q, invalid
	}
	for args = args[1:]; len(args) > 0; args = args[2:] {
		if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
			return q, invalid
		}
		switch {
		case args[0] == "--device" && q.DeviceID == "" && q.Action != "cancel":
			q.DeviceID = args[1]
		case args[0] == "--request-id" && q.RequestID == "":
			q.RequestID = args[1]
		case args[0] == "--title" && q.Action == "connect" && q.Title == "":
			q.Title = args[1]
		case args[0] == "--question" && q.Action == "ask" && q.Question == nil:
			var err error
			q.Question, err = core.ParseQuestion([]byte(args[1]))
			if err != nil {
				return q, invalid
			}
		case args[0] == "--session" && q.Action == "connect" && q.Session == "":
			q.Session = args[1]
		case args[0] == "--transfer" && q.Action == "connect" && q.Transfer == "":
			q.Transfer = args[1]
		case args[0] == "--progress" && q.Action == "voiceSettings" && q.VoiceProgress == "":
			q.VoiceProgress = args[1]
		case args[0] == "--policy" && q.Action == "voiceSettings" && q.MidWorkPolicy == "":
			q.MidWorkPolicy = args[1]
		case args[0] == "--wake-word" && q.Action == "voiceSettings" && q.WakeWordID == "":
			q.WakeWordID = args[1]
		default:
			return q, invalid
		}
	}
	if q.Action == "ask" && q.Question == nil {
		if q.RequestID == "" {
			return q, invalid
		}
		q.Action = "askResult"
	}
	if q.Transfer != "" && q.Session == "" {
		return q, invalid
	}
	// A partial or conflicting host address must never fall through to a
	// shared launching terminal, even for an explicitly named session.
	claude := present("CLAUDE_CODE_SESSION_ID", "CLAUDECODE", "NEARIC_CLAUDE_BIN")
	thread := os.Getenv("CODEX_THREAD_ID")
	nativeCodex := present("CODEX_THREAD_ID", "CODEX_SANDBOX", "CODEX_CI", "CODEX_TOOL_CALL_ID")
	portable := present("NEARIC_CONTEXT_PROFILE", "NEARIC_CONTEXT_ID")
	// `nearic wrap` owns its terminal: a host agent running inside it (and inheriting its own
	// address variables) is addressed by the wrapper's conversation, which receives voice input.
	wrapped := os.Getenv("NEARIC_WRAPPED") == "1" && os.Getenv("NEARIC_CONTEXT_PROFILE") != "" && os.Getenv("NEARIC_CONTEXT_ID") != ""
	switch {
	case wrapped:
		q.Platform, q.Profile, q.Conversation = "portable", os.Getenv("NEARIC_CONTEXT_PROFILE"), os.Getenv("NEARIC_CONTEXT_ID")
	case (claude && nativeCodex) || (portable && (claude || nativeCodex)):
		q.Platform = "conflict" // Incomplete address, rejected even for profile-wide commands.
	case claude:
		q.Platform = "claude"
		claudeAddress(&q)
	case nativeCodex:
		q.Platform = "codex"
		if profile, err := codex.RuntimeProfile(); err == nil && thread != "" {
			q.Platform, q.Profile, q.Conversation = "codex", profile, thread
		}
	case portable:
		q.Platform, q.Profile, q.Conversation = "portable", os.Getenv("NEARIC_CONTEXT_PROFILE"), os.Getenv("NEARIC_CONTEXT_ID")
	case os.Getenv("NEARIC_SHELL_ID") != "":
		q.Platform, q.Profile, q.Conversation = "terminal", "shell", os.Getenv("NEARIC_SHELL_ID")
		q.ShellPID, _ = strconv.Atoi(os.Getenv("NEARIC_SHELL_PID"))
	}
	return q, nil
}

func present(names ...string) bool {
	for _, name := range names {
		if _, ok := os.LookupEnv(name); ok {
			return true
		}
	}
	return false
}
