package codex

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

func TestOwnerSubmissionCodex(t *testing.T) {
	adapter := NewVoiceAdapter(nil)
	target := core.BindingTarget{SessionID: core.NewOperationID(), ConversationID: core.NewOperationID()}
	now := time.Now()
	st := &codexPassiveTurnState{since: now.Add(-time.Minute)}
	turn := core.NewOperationID()
	var events []core.PassiveKeyboardEvent
	send := func(kind string, when time.Time, payload map[string]any) {
		line, _ := json.Marshal(map[string]any{"type": kind, "timestamp": when, "payload": payload})
		adapter.consumeCodexTranscriptLine(target, line, st, func(e core.PassiveKeyboardEvent) { events = append(events, e) })
	}
	user := map[string]any{"type": "user_message", "message": "  original\ntext "}
	send("event_msg", now, user)
	send("event_msg", now, map[string]any{"type": "task_started", "turn_id": turn})
	send("response_item", now, map[string]any{"type": "message", "role": "user", "content": []any{map[string]string{"type": "input_text", "text": "generated"}}})
	send("event_msg", now.Add(-2*time.Minute), user)
	user["source"] = "scheduler"
	send("event_msg", now, user)
	delete(user, "source")
	send("event_msg", now, user)
	adapter.mu.Lock()
	adapter.claimVoiceAppTurnLocked(turn)
	adapter.mu.Unlock()
	send("event_msg", now, user)
	if len(events) != 1 || events[0].Kind != core.EventOwnerMessage || events[0].AtMs != now.UnixMilli() || events[0].UserTranscript != user["message"] || events[0].UserMessageID == "" || events[0].TurnID != turn {
		t.Fatalf("events %+v", events)
	}
}
