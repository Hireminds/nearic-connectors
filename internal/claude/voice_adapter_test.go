package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

type fakeClaudeStreamRuntime struct {
	mu           sync.Mutex
	inputs       []string
	toolStarted  chan struct{}
	releaseTool  chan struct{}
	steerWritten chan string
}

func newFakeClaudeStreamRuntime() *fakeClaudeStreamRuntime {
	return &fakeClaudeStreamRuntime{
		toolStarted:  make(chan struct{}, 1),
		releaseTool:  make(chan struct{}),
		steerWritten: make(chan string, 2),
	}
}

func (f *fakeClaudeStreamRuntime) serve(conn net.Conn) {
	defer conn.Close()
	var writeMu sync.Mutex
	send := func(v any) {
		raw, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = conn.Write(append(raw, '\n'))
		writeMu.Unlock()
	}

	inFlight := false
	var stateMu sync.Mutex

	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		var msg struct {
			Type      string `json:"type"`
			SessionID string `json:"session_id"`
			Message   struct {
				Content string `json:"content"`
			} `json:"message"`
			Request struct {
				Subtype string `json:"subtype"`
			} `json:"request"`
		}
		if json.Unmarshal(scanner.Bytes(), &msg) != nil {
			continue
		}
		if msg.Type == "control_request" && msg.Request.Subtype == "interrupt" {
			send(map[string]any{"type": "result", "subtype": "interrupted"})
			continue
		}
		if msg.Type != "user" {
			continue
		}
		content := msg.Message.Content
		f.mu.Lock()
		f.inputs = append(f.inputs, content)
		f.mu.Unlock()

		stateMu.Lock()
		busyNow := inFlight
		if !busyNow {
			inFlight = true
		}
		stateMu.Unlock()

		if busyNow {
			f.steerWritten <- content
			continue
		}

		if strings.Contains(content, "многошаговый аудит") {
			go func() {
				// Pre-tool commentary + tool_use block.
				send(map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type":          "content_block_start",
						"content_block": map[string]any{"type": "text", "phase": "commentary"},
					},
				})
				send(map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type":  "content_block_delta",
						"delta": map[string]any{"type": "text_delta", "text": "Проверяю хуки плагина Claude..."},
					},
				})
				send(map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type":          "content_block_start",
						"content_block": map[string]any{"type": "tool_use", "name": "Bash"},
					},
				})
				f.toolStarted <- struct{}{}
				<-f.releaseTool
				// Tool step finished -> emit user tool_result boundary!
				send(map[string]any{
					"type": "user",
					"message": map[string]any{
						"role":    "user",
						"content": []map[string]any{{"type": "tool_result", "content": "ok"}},
					},
				})
				steered := <-f.steerWritten
				reply := "Готово с учётом: " + steered
				send(map[string]any{"type": "stream_event", "event": map[string]any{"type": "message_start"}})
				send(map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type":  "content_block_delta",
						"delta": map[string]any{"type": "text_delta", "text": reply},
					},
				})
				stateMu.Lock()
				inFlight = false
				stateMu.Unlock()
				send(map[string]any{"type": "result", "subtype": "success", "result": reply})
			}()
		} else {
			go func() {
				send(map[string]any{"type": "stream_event", "event": map[string]any{"type": "message_start"}})
				send(map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type":  "content_block_delta",
						"delta": map[string]any{"type": "text_delta", "text": "Чистый ответ Claude без тегов."},
					},
				})
				stateMu.Lock()
				inFlight = false
				stateMu.Unlock()
				send(map[string]any{"type": "result", "subtype": "success", "result": "Чистый ответ Claude без тегов."})
			}()
		}
	}
}

func TestClaudeVoiceAdapterIsolationSteerQueueAndCleanDeltas(t *testing.T) {
	runtimes := map[string]*fakeClaudeStreamRuntime{}
	var rmu sync.Mutex

	adapter := NewVoiceAdapter(func(_ context.Context, convID string) (StreamProcess, error) {
		c1, c2 := net.Pipe()
		rt := newFakeClaudeStreamRuntime()
		rmu.Lock()
		runtimes[convID] = rt
		rmu.Unlock()
		go rt.serve(c2)
		return c1, nil
	})
	defer adapter.Close()

	convA := "12345678-1234-4234-8234-1234567890ab"
	convB := "87654321-4321-4321-8321-ba0987654321"
	targetA := core.BindingTarget{SessionID: "5d2f18a0-9e42-4c11-9d4e-0192837465ab", ConversationID: convA}
	_ = adapter.Prewarm(context.Background(), core.BindingTarget{SessionID: "7a1c22b1-3d44-4e55-8f66-112233445566", ConversationID: convB})

	// 1. Direct idle turn to convA must never touch convB and must stream deltas in < 50 ms.
	done1 := make(chan string, 1)
	t0 := time.Now()
	var deltaLatency time.Duration
	st1, err := adapter.DeliverTurn(context.Background(), targetA, core.InboundVoiceTurn{
		TurnID:          "11111111-2222-4333-8444-555555555555",
		TargetSessionID: targetA.SessionID,
		Transcript:      "Статус сборки?",
		MidWorkPolicy:   core.PolicySteer,
	}, func(kind core.OutboundEventKind, text string) {
		if kind == core.EventAssistantDelta && deltaLatency == 0 {
			deltaLatency = time.Since(t0)
		}
		if kind == core.EventTurnCompleted {
			done1 <- text
		}
	})
	if err != nil || st1 != core.DeliveryStartedIdle {
		t.Fatalf("deliver idle: %v %v", st1, err)
	}
	if res := <-done1; res != "Чистый ответ Claude без тегов." || strings.Contains(res, "[voice]") {
		t.Fatalf("unexpected reply: %q", res)
	}
	if deltaLatency > 50*time.Millisecond {
		t.Fatalf("delta latency exceeded 50ms: %v", deltaLatency)
	}
	rmu.Lock()
	rtB := runtimes[convB]
	rtA := runtimes[convA]
	rmu.Unlock()
	rtB.mu.Lock()
	if len(rtB.inputs) != 0 {
		t.Fatalf("convB received leaked input: %v", rtB.inputs)
	}
	rtB.mu.Unlock()

	// 2. Multi-step turn with inter_tick_progress + steer between tool steps!
	progCh := make(chan string, 2)
	steerDone := make(chan string, 1)
	_, err = adapter.DeliverTurn(context.Background(), targetA, core.InboundVoiceTurn{
		TurnID:          "22222222-3333-4444-8555-666666666666",
		TargetSessionID: targetA.SessionID,
		Transcript:      "Выполни многошаговый аудит",
		MidWorkPolicy:   core.PolicySteer,
	}, func(kind core.OutboundEventKind, text string) {
		if kind == core.EventInterTickProgress {
			progCh <- text
		}
	})
	if err != nil {
		t.Fatalf("start audit: %v", err)
	}
	<-rtA.toolStarted
	if p := <-progCh; p != "Проверяю хуки плагина Claude..." {
		t.Fatalf("unexpected progress: %q", p)
	}

	ackCh := make(chan core.VoiceDeliveryStatus, 1)
	go func() {
		st, _ := adapter.DeliverTurn(context.Background(), targetA, core.InboundVoiceTurn{
			TurnID:          "33333333-4444-4555-8666-777777777777",
			TargetSessionID: targetA.SessionID,
			Transcript:      "И проверь macOS JXA",
			MidWorkPolicy:   core.PolicySteer,
		}, func(kind core.OutboundEventKind, text string) {
			if kind == core.EventTurnCompleted {
				steerDone <- text
			}
		})
		ackCh <- st
	}()

	time.Sleep(20 * time.Millisecond)
	close(rtA.releaseTool)

	if st := <-ackCh; st != core.DeliveryInjectedSteer {
		t.Fatalf("expected injected_steer, got %s", st)
	}
	if finalText := <-steerDone; !strings.Contains(finalText, "И проверь macOS JXA") {
		t.Fatalf("steered prompt missing in final output: %q", finalText)
	}
}
