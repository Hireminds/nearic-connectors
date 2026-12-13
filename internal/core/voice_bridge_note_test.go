package core

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type deliveryNote string

func (n deliveryNote) Reason() string { return string(n) }
func (n deliveryNote) Error() string  { return string(n) }

func TestAckTurnLogsQueuedLockNoteOnlyForPositiveDelivery(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "voice-bridge.jsonl")
	b := &ConnectorVoiceBridge{logPath: logPath, opts: VoiceBridgeOptions{Adapter: &stubVoiceAdapter{kind: AdapterCodex}}}
	turn := InboundVoiceTurn{TurnID: "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d", TargetSessionID: "5d2f18a0-9e42-4c11-9d4e-0192837465ab"}
	note := deliveryNote(deliveryNoteCodexThreadLockedQueued)

	b.ackTurn(nil, turn, DeliveryStartedIdle, adapterFailureReason(DeliveryStartedIdle, note), time.Now())
	if log := readBridgeLog(t, logPath); !strings.Contains(log, `"deliveryStatus":"started_idle","reason":"codex_thread_locked_queued"`) {
		t.Fatalf("missing queued-lock note in log: %s", log)
	}

	// The note never doubles as a failure reason.
	b.ackTurn(nil, turn, DeliveryRuntimeOffline, adapterFailureReason(DeliveryRuntimeOffline, note), time.Now())
	lines := strings.Split(strings.TrimSpace(readBridgeLog(t, logPath)), "\n")
	if last := lines[len(lines)-1]; strings.Contains(last, "reason") || !strings.Contains(last, "runtime_offline") {
		t.Fatalf("unexpected negative ack log: %s", last)
	}
	b.ackTurn(nil, turn, DeliveryInjectedSteer, "codex_steer_failed", time.Now())
	lines = strings.Split(strings.TrimSpace(readBridgeLog(t, logPath)), "\n")
	if last := lines[len(lines)-1]; strings.Contains(last, "reason") {
		t.Fatalf("positive ack logged a failure reason: %s", last)
	}
}
