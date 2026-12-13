package core

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func useTestBridgeProfile(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home)
}

func readBridgeLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		var entry bridgeLogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil || entry.Timestamp.IsZero() || entry.Timestamp.Location() != time.UTC || entry.Event == "" {
			t.Fatalf("invalid log entry: %v", err)
		}
	}
	return string(data)
}

type testDeliveryError string

func (e testDeliveryError) Error() string  { return "private-stderr" }
func (e testDeliveryError) Reason() string { return string(e) }

func TestBridgeAckReasonsAndLogPrivacy(t *testing.T) {
	const sid = "5d2f18a0-9e42-4c11-9d4e-0192837465ab"
	const tid = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
	for _, tc := range []struct {
		name, reason string
		status       VoiceDeliveryStatus
	}{
		{"invalid", "invalid_turn", DeliveryContextMismatch},
		{"unbound", "binding_missing", DeliveryRuntimeOffline},
		{"disabled", "wake_disabled", DeliveryRuntimeOffline},
		{"mismatch", "invalid_conversation_id", DeliveryContextMismatch},
		{"unmatched", "adapter_missing", DeliveryRuntimeOffline},
		{"wrapped", "codex_binary_missing", DeliveryRuntimeOffline},
		{"untrusted", "", DeliveryRuntimeOffline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTestBridgeProfile(t)
			var adapter VoiceRuntimeAdapter = &stubVoiceAdapter{kind: AdapterCodex, onDeliver: func(context.Context, BindingTarget, InboundVoiceTurn, VoiceTurnEventSink) (VoiceDeliveryStatus, error) {
				if tc.name == "untrusted" {
					return "private-status", testDeliveryError("private-error")
				}
				return tc.status, fmt.Errorf("private-wrapper: %w", testDeliveryError("codex_binary_missing"))
			}}
			if tc.name == "unmatched" {
				adapter = NewMultiVoiceAdapter(nil)
			}
			sessions := []BridgeSessionBinding{{
				SessionID: sid, SourceKey: "private-source-key", ContextKey: "private-context-key",
				ConversationID: "private-conversation", ProjectDir: "/private-project",
				Platform: "codex", VoiceWakeCapable: tc.name != "disabled",
			}}
			if tc.name == "unbound" {
				sessions = nil
			}
			bridge, err := NewConnectorVoiceBridge(VoiceBridgeOptions{
				AuthProvider: func(context.Context) (VoiceBridgeAuth, error) {
					return VoiceBridgeAuth{BearerToken: "private-bearer"}, nil
				},
				Adapter: adapter, InitialSessions: sessions,
			})
			if err != nil {
				t.Fatal(err)
			}
			id := tid
			if tc.name == "invalid" {
				id = "private-bad-id"
			}
			msg, _ := json.Marshal(map[string]any{
				"type": "bridge.turn.deliver", "turnId": id, "sessionId": sid,
				"transcript": "private-transcript", "interruptedContext": map[string]string{"spokenPrefix": "private-prefix"},
			})
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			_ = server.SetReadDeadline(time.Now().Add(3 * time.Second))
			ws := &wsClientConn{conn: client}
			bridge.activeWs = ws
			bridge.state = BridgeReady
			peer := &testWsPeer{conn: server, br: bufio.NewReader(server)}
			go bridge.handleServerJSON(context.Background(), ws, msg, nil)
			ack := peer.readJSON(t)
			reason, hasReason := ack["reason"]
			if ack["type"] != "bridge.turn.ack" || ack["deliveryStatus"] != string(tc.status) || ack["sessionId"] != sid ||
				hasReason != (tc.reason != "") || (hasReason && reason != tc.reason) || strings.Contains(fmt.Sprint(ack), "private-") {
				t.Fatalf("unexpected ack: %v", ack)
			}
			log := readBridgeLog(t, bridge.logPath)
			if strings.Contains(log, "private-") || strings.Contains(log, tid) || strings.Contains(log, sid) ||
				!strings.Contains(log, `"durationMs":`) || !strings.Contains(log, `"sessionId":"5d2f18a0"`) || (hasReason && !strings.Contains(log, tc.reason)) {
				t.Fatal("invalid or unsafe delivery diagnostics")
			}
		})
	}
}

func TestVoiceBridgeLogRotationAndConcurrentWriters(t *testing.T) {
	useTestBridgeProfile(t)
	dir, err := privateRouteDirectory()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "voice-bridge.jsonl")
	if voiceBridgeLogPath() != path {
		t.Fatal("log must share the route directory")
	}
	if err := os.WriteFile(path+".1", []byte("old backup"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, voiceBridgeLogLimit-1), 0644); err != nil {
		t.Fatal(err)
	}
	const sid = "5d2f18a0-9e42-4c11-9d4e-0192837465ab"
	bridge := &ConnectorVoiceBridge{
		opts:      VoiceBridgeOptions{Adapter: &stubVoiceAdapter{kind: AdapterCodex}},
		logPath:   path,
		bindings:  map[string]BridgeSessionBinding{sid: {SessionID: sid}},
		seqByTurn: make(map[string]int),
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bridge.emitPassiveKeyboardEvent(PassiveKeyboardEvent{
				SessionID: sid, TurnID: "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d",
				Kind: "private-kind", Text: "private-reply", UserTranscript: "private-transcript",
			})
		}()
	}
	wg.Wait()
	for _, name := range []string{path, path + ".1"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 || info.Size() > voiceBridgeLogLimit || (name != path && info.Size() != voiceBridgeLogLimit-1) {
			t.Fatalf("wrong log mode or size: %v, %d", info.Mode(), info.Size())
		}
	}
	log := readBridgeLog(t, path)
	if strings.Count(log, "\n") != 32 || strings.Contains(log, "private-") || !strings.Contains(log, `"origin":"keyboard"`) {
		t.Fatal("unsafe or incomplete concurrent log")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Fatalf("expected two log files, got %v, %v", entries, err)
	}
}

func TestVoiceBridgeLogsOnlySafeRouteStatusDiagnostics(t *testing.T) {
	x, q, _ := scenario(t)
	q.Conversation = "private-chat"
	x.enroll(q, "")
	x.f.reply = func(map[string]any) (int, any) {
		return 503, outcome("private-server-detail")
	}
	x.f.Unlock()
	_, bindings, err := x.r.LoadVoiceBridgeState(context.Background(), "auto")
	x.f.Lock()
	if err != nil || len(bindings) != 0 {
		t.Fatalf("failed route not skipped: %d bindings, %v", len(bindings), err)
	}
	logRouteStatusError("private-platform", fmt.Errorf("private-url: %w", context.DeadlineExceeded))
	log := readBridgeLog(t, voiceBridgeLogPath())
	if strings.Contains(log, "private-") || strings.Contains(log, x.r.origin) || strings.Contains(log, os.Getenv("HOME")) {
		t.Fatal("private diagnostics leaked")
	}
	for _, key := range []string{"contextKey", "sourceKey"} {
		if strings.Contains(log, x.f.received[0][key].(string)) {
			t.Fatalf("%s leaked", key)
		}
	}
	lines := strings.Split(strings.TrimSpace(log), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected two route diagnostics, got %d", len(lines))
	}
	for i, line := range lines {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) != nil || entry["event"] != "bridge.route_status_error" {
			t.Fatal("invalid route diagnostics")
		}
		if i == 0 && (len(entry) != 5 || entry["httpStatus"] != float64(503) || entry["platform"] != "portable" || entry["reason"] != "invalid_response") {
			t.Fatal("expected sanitized HTTP failure")
		}
		if i == 1 && (len(entry) != 4 || entry["platform"] != "unknown" || entry["reason"] != "timeout") {
			t.Fatal("expected sanitized timeout")
		}
	}
}
