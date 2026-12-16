package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

func TestRuntimeUsesOnlyHostConversationAndChannelOperations(t *testing.T) {
	profile := t.TempDir()
	t.Setenv("CODEX_HOME", profile)
	canonical, err := filepath.EvalSymlinks(profile)
	if err != nil {
		t.Fatal(err)
	}
	const thread = "00000000-0000-4000-8000-000000000001"
	const device = "00000000-0000-4000-8000-000000000002"
	const request = "00000000-0000-4000-8000-000000000003"
	const meta = `{"threadId":"` + thread + `"}`
	for _, tc := range []struct{ name, meta, args, action, deviceID, requestID, outcome string }{
		{use, meta, "{}", "connect", "", "", "authorization_pending"},
		{status, meta, `{"deviceId":"` + device + `"}`, "ping", device, "", "pending"},
		{continueOperation, meta, `{"deviceId":"` + device + `","requestId":"` + request + `"}`, "continue", device, request, "connected"},
		{continueOperation, meta, "{}", "continue", "", "", "connected"},
		{cancelOperation, meta, "{}", "cancel", "", "", "cancelled"},
		{sessionStatus, meta, "{}", "status", "", "", "status"},
		{listSessions, meta, "{}", "sessions", "", "", "sessions"},
		{disconnect, meta, "{}", "disconnect", "", "", "disconnected"},
		{logout, meta, "{}", "logout", "", "", "logged_out"},
		{logout, "{}", "{}", "", "", "", "context_unverified"},
		{use, "{}", `{"session":"design"}`, "", "", "", "context_unverified"},
		{use, meta, `{"transfer":"challenge"}`, "", "", "", "invalid_arguments"},
		{use, meta, `{"session":null}`, "", "", "", "invalid_arguments"},
		{use, meta, `{"session":"design","profile":"other"}`, "", "", "", "invalid_arguments"},
		{status, meta, `{"session":"design"}`, "", "", "", "invalid_arguments"},
		{disconnect, meta, `{"requestId":"` + request + `"}`, "", "", "", "invalid_arguments"},
		{prepare, meta, "{}", "", "", "", "invalid_arguments"},
		{use, meta, `{"threadId":"` + thread + `"}`, "", "", "", "invalid_arguments"},
		{status, meta, `{"requestId":null}`, "", "", "", "invalid_arguments"},
		{cancelOperation, meta, `{"deviceId":"` + device + `"}`, "", "", "", "invalid_arguments"},
		{continueOperation, "{}", "{}", "", "", "", "context_unverified"},
		{use, `{"threadId":false}`, "{}", "", "", "", "context_unverified"},
		{use, `{"threadId":"` + thread + `","ai.opencode/sessionID":"foreign"}`, "{}", "", "", "", "context_unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tc.name + `","arguments":` + tc.args + `,"_meta":` + tc.meta + `}}`
			var output bytes.Buffer
			var received []core.RuntimeRequest
			err := ServeRuntime(context.Background(), strings.NewReader(input), &output, "fixture", func(_ context.Context, q core.RuntimeRequest) core.RuntimeResult {
				received = append(received, q)
				return core.RuntimeResult{"outcome": tc.outcome, "verificationUri": "https://example.org/approve"}
			})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(output.String(), thread) {
				t.Fatal("conversation address leaked")
			}
			if tc.action != "" && !strings.Contains(output.String(), "https://example.org/approve") {
				t.Fatal("lost runtime fields")
			}
			result, failed := decodeToolResult(t, json.NewDecoder(&output))
			if result.Outcome != tc.outcome || failed != (tc.action == "") {
				t.Fatalf("unexpected result %+v, failed=%v", result, failed)
			}
			if tc.action == "" {
				if len(received) != 0 {
					t.Fatal("rejected call reached runtime")
				}
				return
			}
			want := core.RuntimeRequest{Platform: "codex", Profile: canonical, Conversation: thread, Action: tc.action, DeviceID: tc.deviceID, RequestID: tc.requestID}
			if len(received) != 1 || received[0] != want {
				t.Fatalf("got %+v, want %+v", received, want)
			}
		})
	}
}

func TestRuntimeSelectionKeepsActualCaller(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	const thread = "00000000-0000-4000-8000-000000000001"
	const input = `{"id":1,"method":"tools/call","params":{"name":"nearic_use","arguments":{"session":"Дизайн","title":"Обзор","transfer":"opaque-challenge"},"_meta":{"threadId":"` + thread + `"}}}`
	var output bytes.Buffer
	err := ServeRuntime(context.Background(), strings.NewReader(input), &output, "fixture", func(_ context.Context, q core.RuntimeRequest) core.RuntimeResult {
		if q.Action != "connect" || q.Session != "Дизайн" || q.Title != "Обзор" || q.Transfer != "opaque-challenge" || q.Conversation != thread {
			t.Fatalf("unexpected selection %+v", q)
		}
		return core.RuntimeResult{"outcome": "transfer_required", "transfer": "new-challenge"}
	})
	if err != nil || !strings.Contains(output.String(), "new-challenge") {
		t.Fatalf("challenge lost: %v %s", err, output.String())
	}
	if result, failed := decodeToolResult(t, json.NewDecoder(&output)); failed || result.Outcome != "transfer_required" {
		t.Fatalf("unexpected challenge result %+v, failed=%v", result, failed)
	}
}

func TestRuntimeSupportsClaudeCodePreToolContextWithoutSchemaLeak(t *testing.T) {
	codexDir := t.TempDir()
	claudeDir := t.TempDir()
	t.Setenv("CODEX_HOME", codexDir)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	canonicalClaude, err := filepath.EvalSymlinks(claudeDir)
	if err != nil {
		t.Fatal(err)
	}

	// 1. tools/list must NOT advertise nearicContext so Codex strict schema checks stay unchanged.
	var listOut bytes.Buffer
	err = ServeRuntime(context.Background(), strings.NewReader(`{"id":1,"method":"tools/list"}`), &listOut, "fixture", func(_ context.Context, _ core.RuntimeRequest) core.RuntimeResult {
		return core.RuntimeResult{"outcome": "ok"}
	})
	if err != nil || strings.Contains(listOut.String(), "nearicContext") {
		t.Fatalf("tools/list leaked nearicContext: %v %s", err, listOut.String())
	}

	// 2. Valid Claude Code UUID and Cowork session_* IDs route to Platform="claude" without _meta.threadId.
	for _, sid := range []string{"00000000-0000-4000-8000-000000000099", "session_01J9COWORK12345678"} {
		input := `{"id":1,"method":"tools/call","params":{"name":"nearic_use","arguments":{"session":"Клиент","nearicContext":{"source":"claude-code","sessionId":"` + sid + `"}}}}`
		var out bytes.Buffer
		var got []core.RuntimeRequest
		err := ServeRuntime(context.Background(), strings.NewReader(input), &out, "fixture", func(_ context.Context, q core.RuntimeRequest) core.RuntimeResult {
			got = append(got, q)
			return core.RuntimeResult{"outcome": "connected"}
		})
		if err != nil {
			t.Fatal(err)
		}
		res, failed := decodeToolResult(t, json.NewDecoder(&out))
		if failed || res.Outcome != "connected" || len(got) != 1 {
			t.Fatalf("unexpected claude mcp result: %+v failed=%v got=%+v", res, failed, got)
		}
		if got[0].Platform != "claude" || got[0].Profile != canonicalClaude || got[0].Conversation != sid || got[0].Session != "Клиент" {
			t.Fatalf("unexpected claude RuntimeRequest: %+v", got[0])
		}
	}

	// 3. Spoofed source, toolu_ IDs, unknown fields, or conflicting Codex _meta.threadId must fail closed.
	for _, bad := range []string{
		`{"id":1,"method":"tools/call","params":{"name":"nearic_use","arguments":{"nearicContext":{"source":"web","sessionId":"00000000-0000-4000-8000-000000000099"}}}}`,
		`{"id":1,"method":"tools/call","params":{"name":"nearic_use","arguments":{"nearicContext":{"source":"claude-code","sessionId":"toolu_12345"}}}}`,
		`{"id":1,"method":"tools/call","params":{"name":"nearic_use","arguments":{"nearicContext":{"source":"claude-code","sessionId":"00000000-0000-4000-8000-000000000099","extra":1}}}}`,
		`{"id":1,"method":"tools/call","params":{"name":"nearic_use","arguments":{"nearicContext":{"source":"claude-code","sessionId":"00000000-0000-4000-8000-000000000099"}},"_meta":{"threadId":"00000000-0000-4000-8000-000000000001"}}}`,
	} {
		var out bytes.Buffer
		_ = ServeRuntime(context.Background(), strings.NewReader(bad), &out, "fixture", func(_ context.Context, _ core.RuntimeRequest) core.RuntimeResult {
			t.Fatal("spoofed call reached runtime")
			return nil
		})
		res, failed := decodeToolResult(t, json.NewDecoder(&out))
		if !failed || res.Outcome != "context_unverified" {
			t.Fatalf("expected context_unverified, got %+v failed=%v", res, failed)
		}
	}
}

func TestRuntimeAskAndPendingQuestionUseHostAddress(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	thread, id := core.NewOperationID(), core.NewOperationID()
	for _, args := range []string{
		`{"question":{"title":"Which?","options":[{"id":"one","label":"One"}]}}`,
		`{"requestId":"` + id + `"}`,
	} {
		input := `{"id":1,"method":"tools/call","params":{"name":"nearic_ask","arguments":` + args + `,"_meta":{"threadId":"` + thread + `"}}}`
		var output bytes.Buffer
		count := 0
		err := ServeRuntime(context.Background(), strings.NewReader(input), &output, "fixture", func(_ context.Context, q core.RuntimeRequest) core.RuntimeResult {
			count++
			if q.Conversation != thread || q.Platform != "codex" || q.Native {
				t.Fatalf("wrong host: %+v", q)
			}
			if strings.Contains(args, "question") {
				if q.Action != "ask" || q.Question == nil || q.Question.Title != "Which?" || len(q.Question.Options) != 1 {
					t.Fatalf("wrong question: %+v", q)
				}
				return core.RuntimeResult{"outcome": "pending", "questionId": id, "requestId": id}
			}
			if q.Action != "askResult" || q.RequestID != id || q.Question != nil {
				t.Fatalf("wrong poll: %+v", q)
			}
			return core.RuntimeResult{"outcome": "answered", "questionId": id, "answer": &core.QuestionAnswer{AnswerID: core.NewOperationID(), Text: "new option"}}
		})
		if err != nil || count != 1 || !strings.Contains(output.String(), id) {
			t.Fatalf("unexpected runtime: %v %s", err, output.String())
		}
	}
}
