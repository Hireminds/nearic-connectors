package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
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

func TestClaudeVoiceAdapterObservesKeyboardTurnsAndPreToolProgress(t *testing.T) {
	claudeCfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeCfg)
	projDir := filepath.Join(claudeCfg, "projects", "-workspace-nearic")
	if err := os.MkdirAll(projDir, 0700); err != nil {
		t.Fatal(err)
	}
	const convID = "77777777-8888-4999-8aaa-bbbbbbbbbbbb"
	const nearicSessionID = "cccccccc-dddd-4eee-8fff-000000000000"
	jsonlPath := filepath.Join(projDir, convID+".jsonl")

	// Historical entry prior to connect -> must not replay!
	oldLine := `{"type":"assistant","uuid":"u0","message":{"id":"m0","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Старый ответ до подключения"}]}}` + "\n"
	if err := os.WriteFile(jsonlPath, []byte(oldLine), 0600); err != nil {
		t.Fatal(err)
	}

	adapter := NewVoiceAdapter(func(context.Context, string) (StreamProcess, error) {
		return nil, io.ErrUnexpectedEOF
	})
	defer adapter.Close()

	events := make(chan core.PassiveKeyboardEvent, 16)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	adapter.SyncObservedBindings(ctx, []core.BindingTarget{{
		SessionID:      nearicSessionID,
		ConversationID: convID,
		Platform:       "claude",
	}}, func(ev core.PassiveKeyboardEvent) {
		events <- ev
	})

	time.Sleep(60 * time.Millisecond)
	f, err := os.OpenFile(jsonlPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate Claude Code multi-record flush: user prompt -> pre-tool text (stop_reason null) -> tool_use -> final end_turn!
	lines := `{"type":"user","uuid":"u1","message":{"role":"user","content":"проверь сборку"}}` + "\n" +
		`{"type":"assistant","uuid":"a1","message":{"id":"m1","role":"assistant","stop_reason":null,"content":[{"type":"text","text":"Запускаю проверку сборки..."}]}}` + "\n" +
		`{"type":"assistant","uuid":"a2","message":{"id":"m1","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_1"}]}}` + "\n" +
		`{"type":"user","uuid":"u2","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"OK"}]}}` + "\n" +
		`{"type":"assistant","uuid":"a3","message":{"id":"m2","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Сборка прошла без ошибок!"}]}}` + "\n"
	if _, err := f.WriteString(lines); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	var got []core.PassiveKeyboardEvent
	for len(got) < 3 {
		select {
		case ev := <-events:
			if strings.Contains(ev.Text, "Старый ответ") {
				t.Fatalf("replayed historical turn before connect: %+v", ev)
			}
			got = append(got, ev)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for Claude keyboard turn events, got %+v", got)
		}
	}
	if got[0].Kind != core.EventInterTickProgress || got[0].Text != "Запускаю проверку сборки..." {
		t.Fatalf("unexpected progress event: %+v", got[0])
	}
	if got[1].Kind != core.EventAssistantDelta || got[1].Text != "Сборка прошла без ошибок!" || got[1].UserTranscript != "проверь сборку" {
		t.Fatalf("unexpected delta event: %+v", got[1])
	}
	if got[2].Kind != core.EventTurnCompleted || got[2].Text != "Сборка прошла без ошибок!" || got[2].TurnID != got[0].TurnID {
		t.Fatalf("unexpected completed event: %+v", got[2])
	}
}
