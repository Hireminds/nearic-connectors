package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func TestAgentMCPUsesEnrolledPlatformAndPerCallAddress(t *testing.T) {
	const a = "00000000-0000-4000-8000-000000000001"
	const b = "00000000-0000-4000-8000-000000000002"
	for _, tc := range []struct {
		host                   agentHost
		field, a, b, namespace string
	}{
		{agentHost{Platform: "codex"}, "threadId", a, b, ""},
		{agentHost{Platform: "opencode", Profile: "server-a"}, "ai.opencode/sessionID", "ses_first", "ses_second", "opencode\x00server-a"},
	} {
		var input, output bytes.Buffer
		for i, v := range []struct{ name, meta, args string }{
			{use, fmt.Sprintf(`{"%s":%q}`, tc.field, tc.a), "{}"},
			{use, fmt.Sprintf(`{"%s":%q}`, tc.field, tc.b), "{}"},
			{use, fmt.Sprintf(`{"%s":%q}`, tc.field, tc.a), `{"deviceId":"` + a + `"}`},
			{use, "{}", `{"sessionId":"` + b + `"}`},
			{use, fmt.Sprintf(`{"%s":%q}`, tc.field, tc.b), `{"threadId":"` + a + `"}`},
			{use, `{"threadId":"` + a + `","ai.opencode/sessionID":"ses_first"}`, "{}"},
			{prepare, fmt.Sprintf(`{"%s":%q}`, tc.field, tc.a), `{"deviceId":"` + a + `"}`},
		} {
			fmt.Fprintf(&input, `{"id":%d,"method":"tools/call","params":{"name":%q,"_meta":%s,"arguments":%s}}`+"\n", i, v.name, v.meta, v.args)
		}
		var calls []verifiedOperation
		err := serveAgent(context.Background(), &input, &output, "test", tc.host, func(_ context.Context, op verifiedOperation) toolsResult {
			calls = append(calls, op)
			return toolsResult{Outcome: "no_devices"}
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 3 || calls[0].thread != tc.a || calls[1].thread != tc.b || calls[1].name != use ||
			calls[2].thread != tc.a || calls[2].args["deviceId"] != a {
			t.Fatalf("wrong source: %+v", calls)
		}
		for _, op := range calls {
			if op.namespace != tc.namespace || op.legacyStatus {
				t.Fatalf("unexpected operation %+v", op)
			}
		}
		d := json.NewDecoder(&output)
		for _, want := range []string{"no_devices", "no_devices", "no_devices", "context_unverified", "invalid_arguments", "context_unverified", "invalid_arguments"} {
			got, _ := decodeToolResult(t, d)
			if got.Outcome != want {
				t.Fatalf("%s: want %s, got %s", tc.host.Platform, want, got.Outcome)
			}
		}
	}
}

func TestAgentMCPReturnsSecondChatsPingWhileFirstIsPending(t *testing.T) {
	const a = "00000000-0000-4000-8000-000000000001"
	const b = "00000000-0000-4000-8000-000000000002"
	const request = `{"id":%d,"method":"tools/call","params":{"name":"nearic_status","arguments":{},"_meta":{"threadId":%q}}}` + "\n"
	input := strings.NewReader(fmt.Sprintf(request, 1, a) + fmt.Sprintf(request, 2, b))
	output, writer := io.Pipe()
	defer output.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	releaseA := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		err := serveAgent(ctx, input, writer, "test", agentHost{Platform: "codex"}, func(_ context.Context, op verifiedOperation) toolsResult {
			if op.thread == a {
				select {
				case <-releaseA:
				case <-ctx.Done():
				}
			}
			return toolsResult{Outcome: "ok", ChannelID: op.thread}
		})
		writer.Close()
		done <- err
	}()
	decoder := json.NewDecoder(output)
	for _, expected := range []struct {
		id      int
		channel string
	}{{2, b}, {1, a}} {
		var reply struct {
			ID     int
			Result struct{ Content []struct{ Text string } }
		}
		if err := decoder.Decode(&reply); err != nil || reply.ID != expected.id || len(reply.Result.Content) != 1 {
			t.Fatalf("expected reply %d, got %+v (%v)", expected.id, reply, err)
		}
		var result toolsResult
		if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), &result); err != nil || result.ChannelID != expected.channel {
			t.Fatalf("expected channel %s, got %+v (%v)", expected.channel, result, err)
		}
		if expected.id == 2 {
			close(releaseA)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDedicatedStatusUsesSameSessionWithoutDevice(t *testing.T) {
	var out bytes.Buffer
	in := strings.NewReader(`{"id":1,"method":"tools/call","params":{"name":"nearic_status","arguments":{}}}` + "\n")
	err := serveSessionChannel(context.Background(), in, &out, "test", "host1", "opaque-target", func(_ context.Context, op verifiedOperation) toolsResult {
		if op.thread != "opaque-target" || op.namespace != "host1" || op.name != status || op.legacyStatus {
			t.Fatalf("%+v", op)
		}
		return toolsResult{Outcome: "no_devices"}
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := decodeToolResult(t, json.NewDecoder(&out))
	if got.Outcome != "no_devices" {
		t.Fatal(got)
	}
}

func TestClaudeUsesExactCompletedShellCall(t *testing.T) {
	const thread = "00000000-0000-4000-8000-000000000001"
	const device = "00000000-0000-4000-8000-000000000002"
	t.Setenv("CLAUDE_CODE_SESSION_ID", device)
	var proof bytes.Buffer
	if err := shellProbe(&proof, "ping", device); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		cmd, session, toolID, proof string
		trusted, allow              bool
	}{
		{"nearic ping --device " + device, thread, "call-A", proof.String(), true, true},
		{"nearic init --device " + device, thread, "call-A", proof.String(), true, false},
		{"nearic ping --device " + thread, thread, "call-A", proof.String(), true, false},
		{"nearic ping --device " + device + "; nearic ping", thread, "call-A", proof.String(), true, false},
		{"nearic ping --device " + device, "", "call-A", proof.String(), true, false},
		{"nearic ping --device " + device, thread, "", proof.String(), true, false},
		{"nearic ping --device " + device, thread, "call-A", "extra " + proof.String(), true, false},
		{"nearic ping --device " + device, thread, "call-A", proof.String(), false, false},
	} {
		event, _ := json.Marshal(map[string]any{"hook_event_name": "PostToolUse", "session_id": tc.session, "tool_name": "Bash", "tool_use_id": tc.toolID,
			"tool_input": map[string]any{"command": tc.cmd}, "tool_response": map[string]any{"stdout": tc.proof}})
		host := agentHost{Platform: "claude", Profile: "work", ProfileDirectory: "/profile/work"}
		if !tc.trusted {
			host = agentHost{}
		}
		var out bytes.Buffer
		called := false
		err := claudeCompletion(context.Background(), bytes.NewReader(event), &out, host, func(_ context.Context, op verifiedOperation) toolsResult {
			called = true
			if op.thread != thread || op.namespace != "claude\x00/profile/work" || op.name != status || op.args["deviceId"] != device || op.legacyStatus {
				t.Fatalf("%+v", op)
			}
			return toolsResult{Outcome: "connected"}
		})
		if tc.trusted && err != nil || tc.allow != called || strings.Contains(out.String(), "connected") != tc.allow {
			t.Fatalf("%s: %v %q", tc.cmd, err, out.String())
		}
	}
}

func TestChatCommandsCannotSignFromShellEnvironment(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "00000000-0000-4000-8000-000000000001")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "00000000-0000-4000-8000-000000000002")
	var out bytes.Buffer
	for _, cmd := range []string{"chat-init", "chat-ping"} {
		out.Reset()
		err := RunAgent(context.Background(), strings.NewReader(""), &out, "test", []string{cmd, t.TempDir()})
		var proof shellReceipt
		if err != nil || json.Unmarshal(out.Bytes(), &proof) != nil || proof.Outcome != "context_unverified" ||
			!probeChallenge.MatchString(proof.Receipt) || strings.Contains(out.String(), "00000000-") {
			t.Fatalf("%s: %v %s", cmd, err, out.String())
		}
	}
}
