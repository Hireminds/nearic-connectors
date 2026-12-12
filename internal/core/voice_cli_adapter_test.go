package core

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestCLIVoiceAdapterWaitAndReplyRoundTrip(t *testing.T) {
	ipcPath := filepath.Join(t.TempDir(), "voice-bridge.ipc.json")
	adapter, err := newCLIVoiceAdapterAt(ipcPath)
	if err != nil {
		t.Fatalf("newCLIVoiceAdapterAt failed: %v", err)
	}
	defer adapter.Close()

	multi := NewMultiVoiceAdapter(map[string]VoiceRuntimeAdapter{
		"cli": adapter,
	})

	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		turnID    = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	)

	emitted := make(chan struct {
		kind OutboundEventKind
		text string
	}, 2)
	sink := func(kind OutboundEventKind, text string) {
		emitted <- struct {
			kind OutboundEventKind
			text string
		}{kind: kind, text: text}
	}

	status, err := multi.DeliverTurn(
		context.Background(),
		BindingTarget{SessionID: sessionID, Platform: "terminal", ConversationID: "shell-1"},
		InboundVoiceTurn{
			TurnID:          turnID,
			TargetSessionID: sessionID,
			Transcript:      "Проверь тесты в сервисе",
		},
		sink,
	)
	if err != nil {
		t.Fatalf("DeliverTurn failed: %v", err)
	}
	if status != DeliveryQueued {
		t.Fatalf("expected DeliveryQueued, got %q", status)
	}

	received, err := waitVoiceTurnAt(context.Background(), ipcPath, sessionID, 3*time.Second, false)
	if err != nil {
		t.Fatalf("waitVoiceTurnAt failed: %v", err)
	}
	if received.Outcome != "voice_turn" || received.TurnID != turnID || received.Transcript != "Проверь тесты в сервисе" {
		t.Fatalf("unexpected received turn: %+v", received)
	}

	res, err := sendVoiceOutboundAt(context.Background(), ipcPath, "/reply", turnID, "Все тесты зелёные!")
	if err != nil {
		t.Fatalf("sendVoiceOutboundAt failed: %v", err)
	}
	if res["outcome"] != "replied" {
		t.Fatalf("unexpected reply result: %+v", res)
	}

	select {
	case ev := <-emitted:
		if ev.kind != EventTurnCompleted || ev.text != "Все тесты зелёные!" {
			t.Fatalf("unexpected emitted event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for turn_completed emission")
	}
}
