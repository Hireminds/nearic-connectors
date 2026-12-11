package core

import (
	"strings"
	"testing"
)

func TestVoiceSessionControlAndSurfaceCapabilitiesValidation(t *testing.T) {
	valid := VoiceSessionControl{
		RequestID:     "c1a2b3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d",
		DeviceID:      "20000000-0000-0000-0000-000000000001",
		VoiceProgress: ProgressAuto,
		MidWorkPolicy: PolicySteer,
		WakeWordID:    "tamagent",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid control, got %v", err)
	}

	for _, bad := range []VoiceSessionControl{
		{VoiceProgress: "loud"},
		{MidWorkPolicy: "drop"},
		{WakeWordID: "Bad Upper!"},
		{RequestID: "not-a-uuid"},
	} {
		if err := bad.Validate(); err == nil {
			t.Fatalf("expected error for %+v", bad)
		}
	}

	if !IsSurfaceVoiceWakeCapable(AdapterCodex) || !IsSurfaceVoiceWakeCapable(AdapterClaudeCode) || !IsSurfaceVoiceWakeCapable(AdapterOpenClaw) {
		t.Fatal("expected local/gateway adapters to be voiceWakeCapable")
	}
	if IsSurfaceVoiceWakeCapable(AdapterRemoteWebReadonly) {
		t.Fatal("pure cloud web surface without background daemon must report voiceWakeCapable=false")
	}

	turn := InboundVoiceTurn{
		TurnID:                  "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d",
		TargetSessionID:         "5d2f18a0-9e42-4c11-9d4e-0192837465ab",
		Transcript:              "Перейди ко второму пункту",
		MidWorkPolicy:           PolicySteer,
		InterruptedSpokenPrefix: "Я проверил первый пункт и",
		InterruptedPlayedMs:     3400,
	}
	if err := turn.Validate(); err != nil {
		t.Fatalf("expected valid inbound turn, got %v", err)
	}
	formatted := turn.FormatTurnUserText()
	if !strings.Contains(formatted, "3.4 с") || !strings.Contains(formatted, "Я проверил первый пункт и") {
		t.Fatalf("missing spoken prefix note in %q", formatted)
	}
}
