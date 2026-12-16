package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestQuestionIsBoundAndCanBePolled(t *testing.T) {
	x, a, b := scenario(t)
	if _, err := ParseQuestion([]byte(`{"title":"Time?","options":[{"id":"a","label":"A"},{"id":"a","label":"B"}]}`)); err == nil {
		t.Fatal("duplicate option accepted")
	}
	a.Question = &Question{Title: "Time?"}
	x.call(a, "ask", "authentication_required")
	a.Question = nil
	a.Title = "Weekly"
	x.call(a, "connect", "authorization_pending")
	allowPoll(t, x.r)
	a.Title = ""
	x.call(a, "continue", "connected")
	if x.f.received[0]["title"] != "Weekly" {
		t.Fatal("title lost during authentication")
	}
	a.Title = strings.Repeat("a", 81)
	x.call(a, "connect", "invalid_request")
	a.Title = ""
	id, answer := NewOperationID(), NewOperationID()
	x.f.reply = func(q map[string]any) (int, any) {
		if q["requestId"] != id || q["contextKey"] != x.f.received[0]["contextKey"] {
			t.Fatal("question leaked to another route")
		}
		if q["action"] == "ask" {
			if q["question"] == nil || q["native"] != true {
				t.Fatal("missing native question")
			}
			return 202, RuntimeResult{"outcome": "pending", "questionId": id}
		}
		if q["question"] != nil || q["native"] != nil {
			t.Fatal("repeated question")
		}
		if q["action"] == "resolveQuestion" {
			if q["answerId"] != answer || q["resolution"] != "accepted" && q["resolution"] != "unknown" {
				t.Fatal("wrong answer id")
			}
			return 200, RuntimeResult{"outcome": q["resolution"], "questionId": id}
		}
		return 200, RuntimeResult{"outcome": "answered", "questionId": id, "answer": &QuestionAnswer{AnswerID: answer, Text: "  text "}}
	}
	a.Native = true
	a.Question = &Question{Title: "Time?"}
	a.RequestID = id
	x.call(a, "ask", "pending")
	a.Question = nil
	b.RequestID = id
	x.call(b, "askResult", "request_not_found")
	for range 2 {
		r := x.call(a, "askResult", "answered")
		if r["answer"].(*QuestionAnswer).Text != "  text " {
			t.Fatal("text changed")
		}
	}
	a.Native = false
	a.AnswerID = answer
	a.Resolution = "accepted"
	x.call(a, "resolveQuestion", "invalid_request")
	a.Native = true
	a.Resolution = "unknown"
	x.call(a, "resolveQuestion", "unknown")
	a.Resolution = "accepted"
	x.call(a, "resolveQuestion", "accepted")
}

func TestOwnerMessageGenerationAndOrigin(t *testing.T) {
	sid := NewOperationID()
	binding := BridgeSessionBinding{SessionID: sid, ConversationID: "original"}
	b := &ConnectorVoiceBridge{opts: VoiceBridgeOptions{Adapter: &stubVoiceAdapter{}}, bindings: map[string]BridgeSessionBinding{sid: binding}, routes: map[string]AccountSessionHint{}, seqByTurn: map[string]int{}, ttlMs: 1000}
	e := PassiveKeyboardEvent{SessionID: sid, TurnID: NewOperationID(), UserMessageID: "key", UserTranscript: " raw ", Kind: EventOwnerMessage, AtMs: time.Now().UnixMilli()}
	b.emitPassiveKeyboardEvent(e)
	b.routes[sid] = AccountSessionHint{SessionID: sid, Generation: 3}
	e.observed = &binding
	b.emitPassiveKeyboardEvent(e)
	binding.Generation = 3
	b.emitPassiveKeyboardEvent(e)
	if len(b.pending) != 1 {
		t.Fatalf("expected one live event, got %d", len(b.pending))
	}
	var raw map[string]any
	if json.Unmarshal(b.pending[0].payload, &raw) != nil || raw["origin"] != "keyboard" || raw["generation"] != float64(3) || raw["seq"] != float64(1) || raw["userMessageId"] != "key" || raw["userTranscript"] != " raw " || raw["atMs"] != float64(e.AtMs) {
		t.Fatalf("wrong event %+v", raw)
	}
}

func TestExplicitQuestionOpensWithoutPollingAndNegotiatesOldService(t *testing.T) {
	x, a, _ := scenario(t)
	x.enroll(a, "One")
	a.Question = &Question{Title: "Когда?"}
	a.RequestID = NewOperationID()
	calls := 0
	x.f.reply = func(q map[string]any) (int, any) {
		calls++
		if q["requestId"] != a.RequestID || q["action"] != "ask" || q["native"] != nil {
			t.Fatalf("wrong question method or key: %+v", q)
		}
		if calls <= 2 && q["replyVia"] != "turn" {
			t.Fatal("missing preference for chat delivery")
		}
		switch calls {
		case 1:
			return 200, RuntimeResult{"outcome": "opened", "questionId": a.RequestID}
		case 2:
			return 400, RuntimeResult{"outcome": "invalid_request"}
		case 3:
			if q["replyVia"] != nil {
				t.Fatal("unexpected new field for old service")
			}
			return 202, RuntimeResult{"outcome": "pending", "questionId": a.RequestID}
		default:
			return 503, RuntimeResult{"outcome": "unavailable"}
		}
	}
	r := x.call(a, "ask", "opened")
	if r["replyVia"] != "turn" || r["message"] == nil || r["answer"] != nil || calls != 1 {
		t.Fatalf("expected a single opening call: %v", r)
	}
	a.RequestID = NewOperationID()
	x.call(a, "ask", "pending")
	a.RequestID = NewOperationID()
	x.call(a, "ask", "result_unknown")
	if calls != 4 {
		t.Fatal("ambiguous request was retried")
	}
}
