package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

func clearAddress(t *testing.T) {
	t.Helper()
	for _, key := range strings.Fields("CLAUDE_CODE_SESSION_ID CLAUDECODE NEARIC_CLAUDE_BIN CODEX_THREAD_ID CODEX_SANDBOX CODEX_CI CODEX_TOOL_CALL_ID NEARIC_CONTEXT_PROFILE NEARIC_CONTEXT_ID NEARIC_SHELL_ID NEARIC_SHELL_PID NEARIC_WRAPPED NEARIC_WRAPPED_SESSION") {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
}

func TestAddressPrecedence(t *testing.T) {
	clearAddress(t)
	const id = "10000000-1111-4111-8111-111111111111"
	check := func(platform, profile, conversation string) {
		t.Helper()
		q, err := commandRequest([]string{"connect", "--session", "design", "--transfer", "token"})
		if err != nil || q.Platform != platform || q.Profile != profile || q.Conversation != conversation || q.Session != "design" || q.Transfer != "token" {
			t.Fatalf("%+v %v", q, err)
		}
	}
	check("", "", "")
	t.Setenv("NEARIC_SHELL_ID", id)
	check("terminal", "shell", id)
	t.Setenv("NEARIC_CONTEXT_PROFILE", "agent")
	check("portable", "agent", "")
	t.Setenv("NEARIC_CONTEXT_ID", "chat")
	check("portable", "agent", "chat")
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CODEX_THREAD_ID", id)
	check("conflict", "", "")
	os.Unsetenv("NEARIC_CONTEXT_ID")
	check("conflict", "", "")
	os.Unsetenv("NEARIC_CONTEXT_PROFILE")
	profile, err := filepath.EvalSymlinks(os.Getenv("CODEX_HOME"))
	if err != nil {
		t.Fatal(err)
	}
	check("codex", profile, id)
	t.Setenv("CLAUDECODE", "1")
	check("conflict", "", "")
	os.Unsetenv("CODEX_THREAD_ID")
	check("claude", "", "")
	t.Setenv("NEARIC_CONTEXT_ID", "chat")
	check("conflict", "", "")
}

func TestCommandOptions(t *testing.T) {
	for _, args := range []string{"status --session x", "sessions --device x", "logout --request-id x", "disconnect --transfer x", "connect --session x --session y", "connect --transfer x", "connect --session", "cancel --device x"} {
		if _, err := commandRequest(strings.Fields(args)); err == nil {
			t.Fatal(args)
		}
	}
}

func TestInteractiveConnect(t *testing.T) {
	var out strings.Builder
	step := 0
	handle := func(_ context.Context, q core.RuntimeRequest) core.RuntimeResult {
		step++
		switch step {
		case 1:
			return core.RuntimeResult{"outcome": "authorization_pending", "verificationUri": "https://example.org", "retryAfterMs": int64(0), "requestId": "login"}
		case 2:
			if q.RequestID != "login" {
				t.Fatal(q)
			}
			return core.RuntimeResult{"outcome": "transfer_required", "session": "design", "transfer": "challenge", "effect": "move_session", "deviceName": "Kitchen", "deviceId": "box-id", "requestId": "login"}
		case 3:
			if q.Transfer != "challenge" || q.RequestID != "" || q.Session != "design" || q.DeviceID != "box-id" {
				t.Fatal(q)
			}
			return core.RuntimeResult{"outcome": "selection_required", "requestId": "select", "devices": []core.ChannelDevice{{ID: "a", Name: "One"}, {ID: "b", Name: "Two"}}}
		default:
			if q.DeviceID != "b" || q.RequestID != "select" || q.Action != "continue" || q.Transfer != "" {
				t.Fatal(q)
			}
			return core.RuntimeResult{"outcome": "connected"}
		}
	}
	r, err := interact(context.Background(), core.RuntimeRequest{Action: "connect", Session: "design"}, handle, strings.NewReader("Да\n9\n2\n"), &out)
	if err != nil || r["outcome"] != "connected" || !strings.Contains(out.String(), "Откройте https://example.org") || !strings.Contains(out.String(), "Kitchen") || !strings.Contains(out.String(), "box-id") || !strings.Contains(out.String(), "отключится") || !strings.Contains(out.String(), "Two") {
		t.Fatal(r, err, out.String())
	}
}

func TestTransferRequiresConsent(t *testing.T) {
	for _, input := range []string{"", "\n", "no\n", "maybe\n"} {
		count := 0
		handle := func(_ context.Context, q core.RuntimeRequest) core.RuntimeResult {
			if q.Action == "status" {
				return core.RuntimeResult{"outcome": "status", "session": "docs"}
			}
			count++
			return core.RuntimeResult{"outcome": "transfer_required", "session": "design", "transfer": "challenge", "effect": "move_session", "deviceName": "Kitchen", "deviceId": "box-id"}
		}
		r, err := interact(context.Background(), core.RuntimeRequest{Action: "continue"}, handle, strings.NewReader(input), io.Discard)
		if err != nil || count != 1 || r["outcome"] != "transfer_declined" || r["session"] != "docs" {
			t.Fatal(r, err)
		}
	}
}
