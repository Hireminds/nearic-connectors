package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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

func TestCodexVoiceAdapterObservesKeyboardTurnsWithoutReplayingHistory(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	sessDir := filepath.Join(codexHome, "sessions", "2026", "12", "12")
	if err := os.MkdirAll(sessDir, 0700); err != nil {
		t.Fatal(err)
	}
	const convID = "55555555-6666-4777-8888-999999999999"
	const nearicSessionID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	jsonlPath := filepath.Join(sessDir, "rollout-2026-12-12-"+convID+".jsonl")

	// Pre-populate historical turn BEFORE connect -> must NOT be spoken!
	history := `{"type":"event_msg","payload":{"type":"task_started","turn_id":"11111111-1111-4111-8111-111111111111"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","id":"msg_old","content":[{"type":"output_text","text":"Старое сообщение до подключения"}]}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"11111111-1111-4111-8111-111111111111","last_agent_message":"Старое сообщение до подключения"}}` + "\n"
	if err := os.WriteFile(jsonlPath, []byte(history), 0600); err != nil {
		t.Fatal(err)
	}

	adapter := NewVoiceAdapter(func(context.Context) (AppServerTransport, error) {
		return nil, errors.New("unused")
	})
	defer adapter.Close()

	events := make(chan core.PassiveKeyboardEvent, 16)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	adapter.SyncObservedBindings(ctx, []core.BindingTarget{{
		SessionID:      nearicSessionID,
		ConversationID: convID,
		Platform:       "codex",
	}}, func(ev core.PassiveKeyboardEvent) {
		events <- ev
	})

	time.Sleep(60 * time.Millisecond)
	f, err := os.OpenFile(jsonlPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	liveTurn := `{"type":"event_msg","payload":{"type":"task_started","turn_id":"22222222-2222-4222-8222-222222222222"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"user","id":"u1","content":[{"type":"input_text","text":"скажи мне что-нибудь"}]}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"commentary","id":"c1","content":[{"type":"output_text","text":"Проверяю статус колонки..."}]}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","id":"f1","content":[{"type":"output_text","text":"Привет, Антон! Я на связи вслух."}]}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"22222222-2222-4222-8222-222222222222","last_agent_message":"Привет, Антон! Я на связи вслух."}}` + "\n"
	if _, err := f.WriteString(liveTurn); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	var got []core.PassiveKeyboardEvent
	for len(got) < 3 {
		select {
		case ev := <-events:
			if strings.Contains(ev.Text, "Старое сообщение") {
				t.Fatalf("replayed historical turn before connect: %+v", ev)
			}
			got = append(got, ev)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for Codex keyboard turn events, got %+v", got)
		}
	}
	if got[0].Kind != core.EventInterTickProgress || got[0].Text != "Проверяю статус колонки..." {
		t.Fatalf("unexpected progress event: %+v", got[0])
	}
	if got[1].Kind != core.EventAssistantDelta || got[1].Text != "Привет, Антон! Я на связи вслух." || got[1].UserTranscript != "скажи мне что-нибудь" {
		t.Fatalf("unexpected delta event: %+v", got[1])
	}
	if got[2].Kind != core.EventTurnCompleted || got[2].Text != "Привет, Антон! Я на связи вслух." || got[2].TurnID != "22222222-2222-4222-8222-222222222222" {
		t.Fatalf("unexpected completed event: %+v", got[2])
	}
}

func requireDeliveryReason(t *testing.T, err error, reason string) {
	t.Helper()
	var diagnostic *VoiceDeliveryError
	if !errors.As(err, &diagnostic) || diagnostic.Reason() != reason || err.Error() != reason {
		t.Fatalf("expected safe diagnostic %q, got %v", reason, err)
	}
}

func TestResolveCodexBinary(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	bin := filepath.Join(home, "bin")
	codexHome := filepath.Join(root, "custom [profile]")
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("PATH", bin)
	t.Setenv("NEARIC_CODEX_BIN", "")
	install := func(base, relative string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(base, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	check := func(override, want string) {
		t.Helper()
		if got, err := resolveCodexBinary(override, root); got != want || err != nil {
			t.Fatalf("resolveCodexBinary(%q) = %q, %v, want %q", override, got, err, want)
		}
	}
	_, err := resolveCodexBinary("", root)
	requireDeliveryReason(t, err, "codex_binary_missing")

	// Add candidates in increasing priority, keeping all earlier ones installed.
	npm := install(home, ".npm-global/bin/codex", 0700)
	local := install(home, ".local/bin/codex", 0600)
	check("", npm)
	if err := os.Chmod(local, 0700); err != nil {
		t.Fatal(err)
	}
	check("", local)
	check("", install(root, "usr/local/bin/codex", 0700))
	check("", install(root, "opt/homebrew/bin/codex", 0700))

	const releases = "packages/app-server-daemon/releases/"
	check("", install(home, ".codex/"+releases+"0.20.0/bin/codex", 0700))
	check("", install(codexHome, releases+"0.9.0/bin/codex", 0700))
	newest := install(codexHome, releases+"0.10.0/bin/codex", 0700)
	install(codexHome, releases+"0.11.0/bin/codex", 0600)
	check("", newest)

	for _, base := range []string{home, root} {
		for _, bundle := range []string{
			"Applications/Codex.app/Contents/Resources/codex",
			"Applications/Codex.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex",
			"Applications/Codex.app/Contents/Resources/codex-cli/bin/codex",
			"Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex",
			"Applications/ChatGPT.app/Contents/Resources/codex-cli/bin/codex",
		} {
			check("", install(base, bundle, 0700))
		}
	}
	cli := install(bin, "codex", 0700)
	check("", cli)
	other := install(bin, "other-codex", 0700)
	t.Setenv("NEARIC_CODEX_BIN", "other-codex")
	check("", other)
	check("codex", cli)
	check(npm, npm)
	for _, invalid := range []string{bin, install(home, "not-executable", 0600), "missing-codex"} {
		_, err := ResolveCodexBinary(invalid)
		requireDeliveryReason(t, err, "codex_binary_missing")
		t.Setenv("NEARIC_CODEX_BIN", invalid)
		_, err = ResolveCodexBinary("")
		requireDeliveryReason(t, err, "codex_binary_missing")
	}
}

func TestSpawnAppServerTransportPathAndFailures(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("NEARIC_CODEX_APP_SERVER_URL", "")
	// Keep a live control socket of the host profile out of this test.
	t.Setenv("CODEX_HOME", t.TempDir())
	bin := filepath.Join(t.TempDir(), "codex")
	t.Setenv("NEARIC_CODEX_BIN", bin)
	spawn := func(ctx context.Context) (AppServerTransport, error) { return SpawnAppServerTransport(ctx, "") }
	adapter := NewVoiceAdapter(spawn)
	defer adapter.Close()
	target := core.BindingTarget{ConversationID: "11111111-2222-3333-4444-555555555555"}
	ctx := context.Background()
	requireDeliveryReason(t, adapter.Prewarm(ctx, target), "codex_binary_missing")
	if err := os.WriteFile(bin, []byte("#!/missing/interpreter\n"), 0700); err != nil {
		t.Fatal(err)
	}
	requireDeliveryReason(t, adapter.Prewarm(ctx, target), "codex_spawn_failed")
	t.Setenv("NEARIC_CODEX_APP_SERVER_URL", "invalid://private-endpoint")
	requireDeliveryReason(t, adapter.Prewarm(ctx, target), "codex_dial_failed")
	t.Setenv("NEARIC_CODEX_APP_SERVER_URL", "")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$* $PATH\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	tr, err := spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	got, err := io.ReadAll(tr)
	if err != nil || string(got) != "app-server --stdio /usr/bin:/bin:/opt/homebrew/bin:/usr/local/bin\n" {
		t.Fatalf("unexpected child environment: %q, %v", got, err)
	}
}

func TestVoiceAdapterRPCFailureReasons(t *testing.T) {
	for _, tc := range []struct{ method, reason string }{
		{"initialize", "codex_initialize_failed"},
		{"thread/resume", "codex_thread_resume_failed"},
		{"turn/start", "codex_turn_start_failed"},
		{"turn/steer", "codex_steer_failed"},
		{"timeout", "rpc_timeout"},
		{"close", "transport_closed"},
	} {
		t.Run(tc.method, func(t *testing.T) {
			client, server := net.Pipe()
			defer server.Close()
			go func() {
				scanner := bufio.NewScanner(server)
				for scanner.Scan() {
					var req struct {
						ID     int
						Method string
					}
					if json.Unmarshal(scanner.Bytes(), &req) != nil || req.ID == 0 {
						continue
					}
					switch tc.method {
					case "close":
						server.Close()
						return
					case "timeout":
						return
					}
					reply := map[string]any{"id": req.ID}
					if req.Method == tc.method {
						reply["error"] = map[string]any{"code": -1, "message": "private RPC text"}
					} else {
						reply["result"] = map[string]any{"turn": map[string]string{"id": "app-turn"}}
					}
					if json.NewEncoder(server).Encode(reply) != nil {
						return
					}
				}
			}()
			adapter := NewVoiceAdapter(func(context.Context) (AppServerTransport, error) { return client, nil })
			defer adapter.Close()
			timeout := 3 * time.Second
			if tc.method == "timeout" {
				timeout = 50 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			target := core.BindingTarget{ConversationID: "11111111-2222-3333-4444-555555555555"}
			deliver := func() (core.VoiceDeliveryStatus, error) {
				return adapter.DeliverTurn(ctx, target, core.InboundVoiceTurn{Transcript: "private input"}, func(core.OutboundEventKind, string) {})
			}
			if tc.method == "turn/steer" {
				if status, err := deliver(); status != core.DeliveryStartedIdle || err != nil {
					t.Fatalf("start: %v, %v", status, err)
				}
			}
			status, err := deliver()
			if status != core.DeliveryRuntimeOffline {
				t.Fatalf("unexpected status %q", status)
			}
			requireDeliveryReason(t, err, tc.reason)
			if tc.method == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("lost deadline cause")
			}
		})
	}
}

func TestVoiceAdapterArchivedSessionReturnsDeliverySessionArchived(t *testing.T) {
	const threadUUID = "11111111-2222-3333-4444-555555555555"
	archivedMsg := "session " + threadUUID + " is archived. Run `codex unarchive " + threadUUID + "` to unarchive it first."
	for _, failMethod := range []string{"thread/resume", "turn/start"} {
		t.Run(failMethod, func(t *testing.T) {
			client, server := net.Pipe()
			defer server.Close()
			go func() {
				scanner := bufio.NewScanner(server)
				for scanner.Scan() {
					var req struct {
						ID     int
						Method string
					}
					if json.Unmarshal(scanner.Bytes(), &req) != nil || req.ID == 0 {
						continue
					}
					reply := map[string]any{"id": req.ID}
					if req.Method == failMethod {
						reply["error"] = map[string]any{"code": -32600, "message": archivedMsg}
					} else {
						reply["result"] = map[string]any{"turn": map[string]string{"id": "app-turn"}}
					}
					if json.NewEncoder(server).Encode(reply) != nil {
						return
					}
				}
			}()
			adapter := NewVoiceAdapter(func(context.Context) (AppServerTransport, error) { return client, nil })
			defer adapter.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			status, err := adapter.DeliverTurn(
				ctx,
				core.BindingTarget{ConversationID: threadUUID},
				core.InboundVoiceTurn{Transcript: "Check status"},
				func(core.OutboundEventKind, string) {},
			)
			if status != core.DeliverySessionArchived {
				t.Fatalf("expected DeliverySessionArchived for %s, got %q (err=%v)", failMethod, status, err)
			}
			if !isArchivedSessionError(err) {
				t.Fatalf("expected wrapped archived RPC error, got %v", err)
			}
			adapter.mu.Lock()
			resumed := adapter.resumedThread[threadUUID]
			adapter.mu.Unlock()
			if resumed {
				t.Fatalf("expected archived thread %s to be cleared from resumedThread", threadUUID)
			}
		})
	}
}
