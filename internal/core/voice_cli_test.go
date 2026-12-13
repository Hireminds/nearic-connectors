package core

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestVoiceCLIOptions(t *testing.T) {
	for _, tc := range []struct {
		args string
		want voiceCLIAction
	}{
		{"listen --json --session abc", voiceCLIAction{name: "listen", jsonOut: true, sessionID: "abc"}},
		{"wait --json", voiceCLIAction{name: "wait", jsonOut: true}},
		{"wait --timeout 0", voiceCLIAction{name: "wait"}},
		{"wait --timeout 7200s --session abc", voiceCLIAction{name: "wait", timeout: 2 * time.Hour, sessionID: "abc"}},
		{"reply Всё готово --json", voiceCLIAction{name: "reply", text: "Всё готово", jsonOut: true}},
		{"reply --turn abc --stdin", voiceCLIAction{name: "reply", text: "Текст", turnID: "abc"}},
		{"progress --session xyz --turn abc шаг --json", voiceCLIAction{name: "progress", text: "шаг", turnID: "abc", sessionID: "xyz", jsonOut: true}},
		{"progress --stdin", voiceCLIAction{name: "progress", text: "Текст"}},
	} {
		got, err := parseVoiceCLIAction(strings.Fields(tc.args), strings.NewReader("Текст\n"))
		if err != nil || got != tc.want {
			t.Errorf("%q: %+v, %v", tc.args, got, err)
		}
	}
	for _, args := range []string{"listen --timeout 1", "listen --turn x", "listen --stdin", "listen text", "wait --timeout -1", "wait --timeout 99999999999999999", "wait --turn x", "reply --session", "reply --stdin text", "progress --turn --json", "progress --timeout 10", "reply --json"} {
		if _, err := parseVoiceCLIAction(strings.Fields(args), strings.NewReader("")); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
}

func TestCurrentVoiceSessionRequiresVerifiedContext(t *testing.T) {
	x, q, _ := scenario(t)
	sid := x.enroll(q, "")["sessionId"].(string)
	t.Setenv("NEARIC_ORIGIN", x.r.origin)
	client := func(string) (*http.Client, error) { return x.r.client, nil }
	q.Action = "status"
	x.f.Unlock()
	defer x.f.Lock()
	for _, status := range []RuntimeRequest{q, {Platform: "conflict"}, {}} {
		if id, err := currentVoiceSession(context.Background(), status, client); err == nil || id != "" {
			t.Fatal("missing context or binding allowed a wildcard")
		}
	}
	x.f.Lock()
	x.f.reply = func(map[string]any) (int, any) {
		return 200, RuntimeResult{"outcome": "status", "signedIn": true, "sessionId": sid}
	}
	x.f.Unlock()
	if id, err := currentVoiceSession(context.Background(), q, client); err != nil || id != sid {
		t.Fatalf("voice session lookup: %q, %v", id, err)
	}
}

func TestWrappedVoiceSessionPinsBareReply(t *testing.T) {
	sid := NewOperationID()
	t.Setenv("NEARIC_WRAPPED", "1")
	t.Setenv("NEARIC_WRAPPED_SESSION", sid)
	got, err := currentVoiceSession(context.Background(), RuntimeRequest{Platform: "portable"}, nil)
	if err != nil || got != sid {
		t.Fatalf("pinned session: %q, %v", got, err)
	}
}
