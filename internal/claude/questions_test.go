package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

func TestQuestionHookCorrelatesLocalCalls(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(channelDisableEnv, "")
	session, second := core.NewOperationID(), core.NewOperationID()
	answer := core.NewOperationID()
	var calls []core.RuntimeRequest
	handle := func(ctx context.Context, q core.RuntimeRequest) core.RuntimeResult {
		calls = append(calls, q)
		if !q.Native || q.Platform != "claude" || q.Profile != "profile" || q.RequestID == "" {
			t.Fatalf("invalid route: %+v", q)
		}
		if q.Action == "resolveQuestion" {
			return core.RuntimeResult{"outcome": q.Resolution}
		}
		if q.Action == "ask" && q.Conversation == second {
			return core.RuntimeResult{"outcome": "pending"}
		}
		return core.RuntimeResult{"outcome": "answered", "answer": &core.QuestionAnswer{AnswerID: answer, OptionIDs: []string{"2"}}}
	}
	hook := func(event, sid, id, tool, title, chosen string) string {
		b, _ := json.Marshal(map[string]any{
			"hook_event_name": event, "session_id": sid, "tool_name": tool, "tool_use_id": id,
			"tool_input": map[string]any{"questions": []any{map[string]any{
				"question": title, "options": []any{map[string]string{"label": "A"}, map[string]string{"label": "B"}},
			}}},
			"tool_response": map[string]any{"answers": map[string]string{title: chosen}},
		})
		var out bytes.Buffer
		QuestionHook(context.Background(), bytes.NewReader(b), &out, "profile", handle)
		return out.String()
	}
	const ask = "AskUserQuestion"
	for _, id := range []string{"a", "b"} {
		hook("PreToolUse", session, id, ask, "When?", "")
	}
	hook("PermissionRequest", session, "", ask, "When?", "")
	hook("PreToolUse", session, "bad", ask, "Your password?", "")
	hook("PermissionRequest", session, "bad", ask, "Your password?", "")
	hook("PermissionRequest", session, "a", "Bash", "When?", "")
	if len(calls) != 0 {
		t.Fatal("ambiguous, sensitive or unrelated request reached Nearic")
	}
	hook("PreToolUse", second, "a", ask, "When?", "")
	out := hook("PermissionRequest", second, "", ask, "When?", "")
	if !bytes.Contains([]byte(out), []byte(`"answers":{"When?":"B"}`)) || len(calls) != 3 || calls[2].Resolution != "unknown" || calls[2].AnswerID != answer || calls[0].Action != "ask" || calls[1].Action != "askResult" || calls[1].RequestID != calls[0].RequestID || calls[1].Question != nil {
		t.Fatalf("unexpected answer %q or callbacks %+v", out, calls)
	}
	hook("PermissionRequest", second, "", ask, "When?", "")
	hook("PostToolUse", second, "a", ask, "When?", "B")
	hook("PostToolUse", second, "a", ask, "When?", "B")
	if len(calls) != 4 || calls[3].Resolution != "accepted" || calls[3].AnswerID != answer || calls[3].RequestID != calls[0].RequestID {
		t.Fatalf("bad receipt %+v", calls)
	}
	t.Setenv(channelDisableEnv, "off")
	if replay := hook("PreToolUse", second, "a", ask, "When?", ""); replay != "" || len(calls) != 4 {
		t.Fatal("replayed delivered native question")
	}
	out = hook("PreToolUse", session, "c", ask, "How?", "")
	hook("PostToolUse", session, "c", ask, "How?", "A")
	if !bytes.Contains([]byte(out), []byte(`"permissionDecision":"allow"`)) || len(calls) != 7 || calls[6].Resolution != "closed" {
		t.Fatalf("wrong native result %q %+v", out, calls)
	}
}

func TestOwnerSubmissionClaude(t *testing.T) {
	sid, conv := core.NewOperationID(), core.NewOperationID()
	now := time.Now()
	st := &claudePassiveTurnState{conversationID: conv, since: now.Add(-time.Minute)}
	var events []core.PassiveKeyboardEvent
	event := map[string]any{"sessionId": conv, "uuid": core.NewOperationID(), "timestamp": now, "type": "user", "message": map[string]string{"role": "user", "content": "  original\ntext "}}
	send := func() {
		b, _ := json.Marshal(event)
		consumeClaudeTranscriptLine(sid, b, now, st, func(e core.PassiveKeyboardEvent) { events = append(events, e) })
	}
	send()
	event["userType"] = "external"
	for k, v := range map[string]any{"isMeta": true, "isSidechain": true, "isCompactSummary": true, "origin": "channel", "sourceToolAssistantUUID": "tool"} {
		event[k] = v
		send()
		delete(event, k)
	}
	event["timestamp"] = now.Add(-2 * time.Minute)
	send()
	event["timestamp"] = now
	send()
	if len(events) != 1 || events[0].Kind != core.EventOwnerMessage || events[0].AtMs != now.UnixMilli() || events[0].UserTranscript != "  original\ntext " || events[0].UserMessageID != event["uuid"] {
		t.Fatalf("events %+v", events)
	}
}
