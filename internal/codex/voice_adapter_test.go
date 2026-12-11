package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

type fakeCodexAppServer struct {
	mu           sync.Mutex
	resumed      []string
	turnInputs   map[string][]string
	steered      []string
	interrupted  []string
	toolHoldCh   chan struct{}
	toolStarted  chan struct{}
	steerArrived chan struct{}
}

func newFakeCodexAppServer() *fakeCodexAppServer {
	return &fakeCodexAppServer{
		turnInputs:   make(map[string][]string),
		toolHoldCh:   make(chan struct{}),
		toolStarted:  make(chan struct{}, 1),
		steerArrived: make(chan struct{}, 1),
	}
}

func (f *fakeCodexAppServer) serveConn(conn net.Conn) {
	defer conn.Close()
	var writeMu sync.Mutex
	send := func(v any) {
		raw, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = conn.Write(append(raw, '\n'))
		writeMu.Unlock()
	}

	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		var req struct {
			ID     *int64         `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			continue
		}
		switch req.Method {
		case "initialize":
			send(map[string]any{"id": *req.ID, "result": map[string]any{"serverInfo": map[string]any{"name": "fake_codex"}}})
		case "initialized":
		case "thread/resume":
			tid, _ := req.Params["threadId"].(string)
			f.mu.Lock()
			f.resumed = append(f.resumed, tid)
			f.mu.Unlock()
			send(map[string]any{"id": *req.ID, "result": map[string]any{"thread": map[string]any{"id": tid}}})
		case "turn/start":
			tid, _ := req.Params["threadId"].(string)
			inputs, _ := req.Params["input"].([]any)
			first, _ := inputs[0].(map[string]any)
			text, _ := first["text"].(string)
			f.mu.Lock()
			f.turnInputs[tid] = append(f.turnInputs[tid], text)
			turnNum := len(f.turnInputs[tid])
			f.mu.Unlock()
			turnID := "app_turn_" + tid[:8] + "_" + string(rune('0'+turnNum))
			send(map[string]any{"id": *req.ID, "result": map[string]any{"turn": map[string]any{"id": turnID}}})

			if strings.Contains(text, "долгая задача") {
				go func() {
					// Emit inter-tick commentary before tool call #1.
					send(map[string]any{
						"method": "item/started",
						"params": map[string]any{"threadId": tid, "item": map[string]any{"id": "c1", "type": "agentMessage", "phase": "commentary"}},
					})
					send(map[string]any{
						"method": "item/agentMessage/delta",
						"params": map[string]any{"threadId": tid, "itemId": "c1", "delta": "Смотрю логи первого шага..."},
					})
					send(map[string]any{
						"method": "item/completed",
						"params": map[string]any{"threadId": tid, "item": map[string]any{"id": "c1", "type": "agentMessage", "phase": "commentary"}},
					})
					// Start tool call #1 and hold until test releases it.
					send(map[string]any{
						"method": "item/started",
						"params": map[string]any{"threadId": tid, "item": map[string]any{"id": "tool1", "type": "commandExecution"}},
					})
					select {
					case f.toolStarted <- struct{}{}:
					default:
					}
					<-f.toolHoldCh
					send(map[string]any{
						"method": "item/completed",
						"params": map[string]any{"threadId": tid, "item": map[string]any{"id": "tool1", "type": "commandExecution"}},
					})
					// Wait for steered voice message to inject right between tool1 completion and tick 2!
					<-f.steerArrived
					send(map[string]any{
						"method": "item/agentMessage/delta",
						"params": map[string]any{"threadId": tid, "itemId": "m2", "delta": "Учёл уточнение на втором шаге!"},
					})
					send(map[string]any{
						"method": "turn/completed",
						"params": map[string]any{"threadId": tid, "turn": map[string]any{"id": turnID, "status": "completed"}},
					})
				}()
			} else {
				go func() {
					send(map[string]any{
						"method": "item/agentMessage/delta",
						"params": map[string]any{"threadId": tid, "itemId": "m1", "delta": "Ответ для треда " + tid[:8]},
					})
					send(map[string]any{
						"method": "turn/completed",
						"params": map[string]any{"threadId": tid, "turn": map[string]any{"id": turnID, "status": "completed"}},
					})
				}()
			}

		case "turn/steer":
			inputs, _ := req.Params["input"].([]any)
			first, _ := inputs[0].(map[string]any)
			text, _ := first["text"].(string)
			f.mu.Lock()
			f.steered = append(f.steered, text)
			f.mu.Unlock()
			send(map[string]any{"id": *req.ID, "result": map[string]any{"accepted": true}})
			select {
			case f.steerArrived <- struct{}{}:
			default:
			}

		case "turn/interrupt":
			tid, _ := req.Params["threadId"].(string)
			appTurn, _ := req.Params["turnId"].(string)
			f.mu.Lock()
			f.interrupted = append(f.interrupted, appTurn)
			f.mu.Unlock()
			send(map[string]any{"id": *req.ID, "result": map[string]any{}})
			send(map[string]any{
				"method": "turn/completed",
				"params": map[string]any{"threadId": tid, "turn": map[string]any{"id": appTurn, "status": "interrupted"}},
			})
		}
	}
}

func TestCodexVoiceAdapterThreadIsolationSteerBetweenTicksAndDeltaLatency(t *testing.T) {
	fake := newFakeCodexAppServer()
	clientConn, serverConn := net.Pipe()
	go fake.serveConn(serverConn)

	adapter := NewVoiceAdapter(func(context.Context) (AppServerTransport, error) {
		return clientConn, nil
	})
	defer adapter.Close()

	threadA := "11111111-2222-3333-4444-555555555555"
	threadB := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	sessionA := core.BindingTarget{SessionID: "5d2f18a0-9e42-4c11-9d4e-0192837465ab", ConversationID: threadA}

	// 1. Two threads open (A and B), voice turn bound ONLY to threadA -> threadB receives 0 inputs!
	doneSimple := make(chan string, 1)
	startTs := time.Now()
	var firstDeltaLatency time.Duration
	status, err := adapter.DeliverTurn(context.Background(), sessionA, core.InboundVoiceTurn{
		TurnID:          "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d",
		TargetSessionID: sessionA.SessionID,
		Transcript:      "Короткий вопрос",
		MidWorkPolicy:   core.PolicySteer,
	}, func(kind core.OutboundEventKind, text string) {
		if kind == core.EventAssistantDelta && firstDeltaLatency == 0 {
			firstDeltaLatency = time.Since(startTs)
		}
		if kind == core.EventTurnCompleted {
			doneSimple <- text
		}
	})
	if err != nil || status != core.DeliveryStartedIdle {
		t.Fatalf("expected started_idle, got %v, %v", status, err)
	}
	reply := <-doneSimple
	if reply != "Ответ для треда 11111111" {
		t.Fatalf("unexpected reply: %q", reply)
	}
	if firstDeltaLatency > 50*time.Millisecond {
		t.Fatalf("expected bridge delta latency < 50ms, got %v", firstDeltaLatency)
	}
	fake.mu.Lock()
	if len(fake.turnInputs[threadB]) != 0 {
		t.Fatalf("thread B was polluted: %v", fake.turnInputs[threadB])
	}
	fake.mu.Unlock()

	// 2. Multi-tool turn + mid-turn steer + interruptedSpokenPrefix context!
	progressCh := make(chan string, 2)
	steeredDone := make(chan string, 1)

	status1, err := adapter.DeliverTurn(context.Background(), sessionA, core.InboundVoiceTurn{
		TurnID:          "11111111-1111-4111-8111-111111111111",
		TargetSessionID: sessionA.SessionID,
		Transcript:      "Запусти: долгая задача",
		MidWorkPolicy:   core.PolicySteer,
	}, func(kind core.OutboundEventKind, text string) {
		if kind == core.EventInterTickProgress {
			progressCh <- text
		}
	})
	if err != nil || status1 != core.DeliveryStartedIdle {
		t.Fatalf("start long turn: %v %v", status1, err)
	}

	if gotProg := <-progressCh; gotProg != "Смотрю логи первого шага..." {
		t.Fatalf("unexpected inter_tick_progress: %q", gotProg)
	}
	<-fake.toolStarted
	deadline := time.Now().Add(time.Second)
	for !adapter.IsInToolCall(threadA) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !adapter.IsInToolCall(threadA) {
		t.Fatal("expected adapter to enter inToolCall state")
	}

	// Inject voice steer WHILE tool1 is executing -> must wait for tool1 completion and return injected_steer!
	steerErrCh := make(chan core.VoiceDeliveryStatus, 1)
	go func() {
		st, err := adapter.DeliverTurn(context.Background(), sessionA, core.InboundVoiceTurn{
			TurnID:                  "22222222-2222-4222-8222-222222222222",
			TargetSessionID:         sessionA.SessionID,
			Transcript:              "Добавь флаг миграции",
			MidWorkPolicy:           core.PolicySteer,
			InterruptedSpokenPrefix: "Я открыл файл",
			InterruptedPlayedMs:     1800,
		}, func(kind core.OutboundEventKind, text string) {
			if kind == core.EventTurnCompleted {
				steeredDone <- text
			}
		})
		if err != nil && !strings.Contains(err.Error(), io.EOF.Error()) {
			t.Errorf("steer error: %v", err)
		}
		steerErrCh <- st
	}()

	time.Sleep(25 * time.Millisecond)
	fake.mu.Lock()
	if len(fake.steered) != 0 {
		t.Fatalf("steer fired BEFORE current tool step finished: %v", fake.steered)
	}
	fake.mu.Unlock()

	close(fake.toolHoldCh)
	if gotStatus := <-steerErrCh; gotStatus != core.DeliveryInjectedSteer {
		t.Fatalf("expected injected_steer, got %s", gotStatus)
	}
	if finalSteered := <-steeredDone; finalSteered != "Учёл уточнение на втором шаге!" {
		t.Fatalf("unexpected steered completion: %q", finalSteered)
	}
	fake.mu.Lock()
	if len(fake.steered) != 1 || !strings.Contains(fake.steered[0], "Я открыл файл") || !strings.Contains(fake.steered[0], "Добавь флаг миграции") {
		t.Fatalf("expected interrupted context in steer input, got %v", fake.steered)
	}
	fake.mu.Unlock()
}
