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
