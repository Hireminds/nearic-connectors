package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

type scriptedCall struct {
	Method string
	Params map[string]any
}

// scriptedAppServer is a newline-delimited JSON-RPC fake of Codex App Server
// whose replies and notifications are driven by each test.
type scriptedAppServer struct {
	handle func(s *scriptedAppServer, call scriptedCall) (result any, rpcErr map[string]any)
	calls  chan scriptedCall

	mu     sync.Mutex
	conn   net.Conn
	sendMu sync.Mutex
	dials  atomic.Int32
}

func newScriptedAppServer(handle func(s *scriptedAppServer, call scriptedCall) (any, map[string]any)) *scriptedAppServer {
	return &scriptedAppServer{handle: handle, calls: make(chan scriptedCall, 256)}
}

// releasablePipe stands for a private stdio child in tests.
type releasablePipe struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func (r *releasablePipe) releaseWhenIdle() bool { return true }
func (r *releasablePipe) Close() error {
	r.once.Do(func() { close(r.closed) })
	return r.Conn.Close()
}

func (s *scriptedAppServer) dial(releasable bool, last **releasablePipe) func(context.Context) (AppServerTransport, error) {
	return func(context.Context) (AppServerTransport, error) {
		client, server := net.Pipe()
		s.dials.Add(1)
		s.mu.Lock()
		s.conn = server
		s.mu.Unlock()
		go s.serve(server)
		if !releasable {
			return client, nil
		}
		p := &releasablePipe{Conn: client, closed: make(chan struct{})}
		if last != nil {
			*last = p
		}
		return p, nil
	}
}

func (s *scriptedAppServer) send(conn net.Conn, v any) {
	raw, _ := json.Marshal(v)
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	_, _ = conn.Write(append(raw, '\n'))
}

func (s *scriptedAppServer) notify(method string, params map[string]any) {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	s.send(conn, map[string]any{"method": method, "params": params})
}

func (s *scriptedAppServer) serve(conn net.Conn) {
	defer conn.Close()
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		var req struct {
			ID     *int64         `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil || req.ID == nil {
			continue
		}
		call := scriptedCall{Method: req.Method, Params: req.Params}
		select {
		case s.calls <- call:
		default:
		}
		result, rpcErr := s.handle(s, call)
		if rpcErr != nil {
			s.send(conn, map[string]any{"id": *req.ID, "error": rpcErr})
		} else {
			if result == nil {
				result = map[string]any{}
			}
			s.send(conn, map[string]any{"id": *req.ID, "result": result})
		}
	}
}

// nextCall waits for the next request with the given method, skipping others.
func (s *scriptedAppServer) nextCall(t *testing.T, method string) scriptedCall {
	t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case call := <-s.calls:
			if call.Method == method {
				return call
			}
		case <-timeout:
			t.Fatalf("timed out waiting for %s", method)
		}
	}
}

func (s *scriptedAppServer) noCall(t *testing.T, method string, wait time.Duration) {
	t.Helper()
	timeout := time.After(wait)
	for {
		select {
		case call := <-s.calls:
			if call.Method == method {
				t.Fatalf("unexpected %s: %v", method, call.Params)
			}
		case <-timeout:
			return
		}
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type recordedEvent struct {
	Kind core.OutboundEventKind
	Text string
}

func eventRecorder() (core.VoiceTurnEventSink, chan recordedEvent) {
	ch := make(chan recordedEvent, 32)
	return func(kind core.OutboundEventKind, text string) { ch <- recordedEvent{kind, text} }, ch
}

func waitEvent(t *testing.T, ch chan recordedEvent, kind core.OutboundEventKind) recordedEvent {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Kind == kind {
				return ev
			}
		case <-timeout:
			t.Fatalf("timed out waiting for %s", kind)
		}
	}
}

func inputText(call scriptedCall) string {
	inputs, _ := call.Params["input"].([]any)
	if len(inputs) == 0 {
		return ""
	}
	first, _ := inputs[0].(map[string]any)
	text, _ := first["text"].(string)
	return text
}

const (
	tierConv    = "0f0e0d0c-0b0a-4908-8706-050403020100"
	tierSession = "5d2f18a0-9e42-4c11-9d4e-0192837465ab"
)

func tierTurn(id, transcript string, policy core.MidWorkPolicy) core.InboundVoiceTurn {
	return core.InboundVoiceTurn{TurnID: id, TargetSessionID: tierSession, Transcript: transcript, MidWorkPolicy: policy}
}

// defaultTierHandler completes every voice turn with a short reply.
func defaultTierHandler(reply string) func(s *scriptedAppServer, call scriptedCall) (any, map[string]any) {
	var turns atomic.Int32
	return func(s *scriptedAppServer, call scriptedCall) (any, map[string]any) {
		tid, _ := call.Params["threadId"].(string)
		switch call.Method {
		case "thread/resume":
			return map[string]any{"thread": map[string]any{"id": tid, "status": map[string]any{"type": "idle"}}}, nil
		case "turn/start":
			id := fmt.Sprintf("voice-app-%d", turns.Add(1))
			go func() {
				time.Sleep(5 * time.Millisecond)
				s.notify("item/agentMessage/delta", map[string]any{"threadId": tid, "itemId": "m-" + id, "delta": reply})
				s.notify("turn/completed", map[string]any{"threadId": tid, "turn": map[string]any{"id": id, "status": "completed"}})
			}()
			return map[string]any{"turn": map[string]any{"id": id}}, nil
		case "turn/interrupt":
			turnID, _ := call.Params["turnId"].(string)
			go s.notify("turn/completed", map[string]any{"threadId": tid, "turn": map[string]any{"id": turnID, "status": "interrupted"}})
			return map[string]any{}, nil
		case "turn/steer":
			turnID, _ := call.Params["expectedTurnId"].(string)
			go func() {
				time.Sleep(5 * time.Millisecond)
				s.notify("item/agentMessage/delta", map[string]any{"threadId": tid, "itemId": "m-steer", "delta": "Учёл голосом"})
				s.notify("turn/completed", map[string]any{"threadId": tid, "turn": map[string]any{"id": turnID, "status": "completed"}})
			}()
			return map[string]any{"turnId": turnID}, nil
		}
		return map[string]any{}, nil
	}
}

func foreignState(a *VoiceAdapter) (appTurnID string, foreign bool, voiced bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.activeByConv[tierConv]
	if st == nil {
		return "", false, false
	}
	return st.appTurnID, st.foreign, st.emit != nil
}

func TestCodexForeignKeyboardTurnHonorsMidWorkPolicy(t *testing.T) {
	target := core.BindingTarget{SessionID: tierSession, ConversationID: tierConv}
	startForeign := func(t *testing.T) (*scriptedAppServer, *VoiceAdapter) {
		t.Helper()
		srv := newScriptedAppServer(defaultTierHandler("Голосовой ответ"))
		adapter := NewVoiceAdapter(srv.dial(false, nil))
		t.Cleanup(func() { adapter.Close() })
		if err := adapter.Prewarm(context.Background(), target); err != nil {
			t.Fatal(err)
		}
		// The keyboard of another client of the same owner starts a turn.
		srv.notify("turn/started", map[string]any{"threadId": tierConv, "turn": map[string]any{"id": "kb-1", "status": "inProgress"}})
		waitUntil(t, "foreign turn tracking", func() bool {
			id, foreign, _ := foreignState(adapter)
			return id == "kb-1" && foreign
		})
		if adapter.IsVoiceTurnActive(tierConv) {
			t.Fatal("a keyboard turn must stay with the transcript observer")
		}
		srv.notify("item/started", map[string]any{"threadId": tierConv, "item": map[string]any{"id": "tool-1", "type": "commandExecution"}})
		waitUntil(t, "foreign tool step", func() bool { return adapter.IsInToolCall(tierConv) })
		return srv, adapter
	}

	t.Run("queue", func(t *testing.T) {
		srv, adapter := startForeign(t)
		emit, events := eventRecorder()
		status, err := adapter.DeliverTurn(context.Background(), target, tierTurn("11111111-1111-4111-8111-111111111111", "Потом проверь логи", core.PolicyQueue), emit)
		if err != nil || status != core.DeliveryQueued {
			t.Fatalf("expected queued, got %v %v", status, err)
		}
		srv.noCall(t, "turn/start", 30*time.Millisecond)
		srv.notify("item/completed", map[string]any{"threadId": tierConv, "item": map[string]any{"id": "tool-1", "type": "commandExecution"}})
		// Codex reports idle just before turn/completed.
		srv.notify("thread/status/changed", map[string]any{"threadId": tierConv, "status": map[string]any{"type": "idle"}})
		srv.notify("turn/completed", map[string]any{"threadId": tierConv, "turn": map[string]any{"id": "kb-1", "status": "completed"}})
		if got := inputText(srv.nextCall(t, "turn/start")); !strings.Contains(got, "Потом проверь логи") {
			t.Fatalf("queued voice input lost: %q", got)
		}
		if ev := waitEvent(t, events, core.EventTurnCompleted); ev.Text != "Голосовой ответ" {
			t.Fatalf("unexpected completion %q", ev.Text)
		}
	})

	t.Run("steer", func(t *testing.T) {
		srv, adapter := startForeign(t)
		emit, events := eventRecorder()
		statusCh := make(chan core.VoiceDeliveryStatus, 1)
		go func() {
			status, err := adapter.DeliverTurn(context.Background(), target, tierTurn("22222222-2222-4222-8222-222222222222", "Добавь флаг", core.PolicySteer), emit)
			if err != nil {
				t.Errorf("steer: %v", err)
			}
			statusCh <- status
		}()
		// The steer waits for the keyboard turn's tool step to finish.
		srv.noCall(t, "turn/steer", 30*time.Millisecond)
		srv.notify("item/completed", map[string]any{"threadId": tierConv, "item": map[string]any{"id": "tool-1", "type": "commandExecution"}})
		call := srv.nextCall(t, "turn/steer")
		if call.Params["expectedTurnId"] != "kb-1" || !strings.Contains(inputText(call), "Добавь флаг") {
			t.Fatalf("unexpected steer %v", call.Params)
		}
		if status := <-statusCh; status != core.DeliveryInjectedSteer {
			t.Fatalf("expected injected_steer, got %s", status)
		}
		if ev := waitEvent(t, events, core.EventTurnCompleted); ev.Text != "Учёл голосом" {
			t.Fatalf("unexpected completion %q", ev.Text)
		}
		if !adapter.rolloutVoiceOwned(tierConv, "KB-1") {
			t.Fatal("a steered keyboard turn must not be voiced again by the observer")
		}
		srv.noCall(t, "turn/start", 20*time.Millisecond)
	})

	t.Run("interrupt", func(t *testing.T) {
		srv, adapter := startForeign(t)
		emit, events := eventRecorder()
		status, err := adapter.DeliverTurn(context.Background(), target, tierTurn("33333333-3333-4333-8333-333333333333", "Стоп, сделай иначе", core.PolicyInterrupt), emit)
		if err != nil || status != core.DeliveryInterruptedAndStarted {
			t.Fatalf("expected interrupted_and_started, got %v %v", status, err)
		}
		if call := srv.nextCall(t, "turn/interrupt"); call.Params["turnId"] != "kb-1" {
			t.Fatalf("interrupted the wrong turn: %v", call.Params)
		}
		srv.nextCall(t, "turn/start")
		if ev := waitEvent(t, events, core.EventTurnCompleted); ev.Text != "Голосовой ответ" {
			t.Fatalf("unexpected completion %q", ev.Text)
		}
	})

	t.Run("keyboard turn completes without a voice sink", func(t *testing.T) {
		srv, adapter := startForeign(t)
		adapter.mu.Lock()
		adapter.foreignIdleGrace = 20 * time.Millisecond
		adapter.mu.Unlock()
		srv.notify("item/agentMessage/delta", map[string]any{"threadId": tierConv, "itemId": "k", "delta": "keyboard"})
		srv.notify("item/completed", map[string]any{"threadId": tierConv, "item": map[string]any{"id": "c", "type": "agentMessage", "phase": "commentary", "text": "x"}})
		srv.notify("turn/completed", map[string]any{"threadId": tierConv, "turn": map[string]any{"id": "kb-1", "status": "failed"}})
		waitUntil(t, "foreign turn cleanup", func() bool { id, _, _ := foreignState(adapter); return id == "" })
		// A missed completion is recovered from the idle status.
		srv.notify("turn/started", map[string]any{"threadId": tierConv, "turn": map[string]any{"id": "kb-2"}})
		waitUntil(t, "second foreign turn", func() bool { id, _, _ := foreignState(adapter); return id == "kb-2" })
		srv.notify("thread/status/changed", map[string]any{"threadId": tierConv, "status": map[string]any{"type": "idle"}})
		waitUntil(t, "idle status cleanup", func() bool { id, _, _ := foreignState(adapter); return id == "" })
		// Turns of threads this adapter never resumed are ignored.
		srv.notify("turn/started", map[string]any{"threadId": "99999999-9999-4999-8999-999999999999", "turn": map[string]any{"id": "x"}})
		time.Sleep(20 * time.Millisecond)
		adapter.mu.Lock()
		n := len(adapter.activeByConv)
		adapter.mu.Unlock()
		if n != 0 {
			t.Fatal("tracked a turn of an unrelated thread")
		}
	})
}

func TestCodexAdoptsTurnRunningAtResume(t *testing.T) {
	base := defaultTierHandler("ok")
	srv := newScriptedAppServer(func(s *scriptedAppServer, call scriptedCall) (any, map[string]any) {
		switch call.Method {
		case "initialize":
			caps, _ := call.Params["capabilities"].(map[string]any)
			if caps["experimentalApi"] != true {
				return nil, map[string]any{"code": -32600, "message": "experimentalApi missing"}
			}
		case "thread/resume":
			return map[string]any{"thread": map[string]any{"id": tierConv, "status": map[string]any{"type": "active", "activeFlags": []string{}}}}, nil
		case "thread/turns/list":
			return map[string]any{"data": []any{map[string]any{"id": "kb-9", "status": "inProgress", "items": []any{}}}}, nil
		}
		return base(s, call)
	})
	adapter := NewVoiceAdapter(srv.dial(false, nil))
	defer adapter.Close()
	target := core.BindingTarget{SessionID: tierSession, ConversationID: tierConv}
	emit, _ := eventRecorder()
	status, err := adapter.DeliverTurn(context.Background(), target, tierTurn("44444444-4444-4444-8444-444444444444", "И ещё", core.PolicyQueue), emit)
	if err != nil || status != core.DeliveryQueued {
		t.Fatalf("expected queued behind the running turn, got %v %v", status, err)
	}
	if call := srv.nextCall(t, "thread/turns/list"); call.Params["limit"] != float64(1) {
		t.Fatalf("unexpected turns query %v", call.Params)
	}
}

func TestCodexStdioIdleReleaseFreesWriterLock(t *testing.T) {
	target := core.BindingTarget{SessionID: tierSession, ConversationID: tierConv}
	base := defaultTierHandler("ok")
	var hold atomic.Bool
	srv := newScriptedAppServer(func(s *scriptedAppServer, call scriptedCall) (any, map[string]any) {
		if call.Method == "turn/start" && hold.Load() {
			go func() {
				time.Sleep(250 * time.Millisecond)
				s.notify("turn/completed", map[string]any{"threadId": tierConv, "turn": map[string]any{"id": "long", "status": "completed"}})
			}()
			return map[string]any{"turn": map[string]any{"id": "long"}}, nil
		}
		return base(s, call)
	})
	var pipe *releasablePipe
	adapter := NewVoiceAdapter(srv.dial(true, &pipe))
	defer adapter.Close()
	adapter.idleGrace = 60 * time.Millisecond
	adapter.prewarmGrace = 200 * time.Millisecond
	isClosed := func(p *releasablePipe) bool {
		select {
		case <-p.closed:
			return true
		default:
			return false
		}
	}

	// A running turn keeps the child (and its lock) for longer than the grace.
	hold.Store(true)
	emit, events := eventRecorder()
	if status, err := adapter.DeliverTurn(context.Background(), target, tierTurn("55555555-5555-4555-8555-555555555555", "долго", core.PolicySteer), emit); err != nil || status != core.DeliveryStartedIdle {
		t.Fatalf("start: %v %v", status, err)
	}
	first := pipe
	time.Sleep(150 * time.Millisecond)
	if isClosed(first) {
		t.Fatal("released the child during an active turn")
	}
	waitEvent(t, events, core.EventTurnCompleted)
	waitUntil(t, "idle release after the turn", func() bool { return isClosed(first) })
	adapter.mu.Lock()
	resumed := len(adapter.resumedThread)
	adapter.mu.Unlock()
	if resumed != 0 {
		t.Fatal("resumed threads must be forgotten with the released child")
	}

	// The next turn starts a fresh child and resumes the thread again.
	hold.Store(false)
	emit, events = eventRecorder()
	if status, err := adapter.DeliverTurn(context.Background(), target, tierTurn("66666666-6666-4666-8666-666666666666", "снова", core.PolicySteer), emit); err != nil || status != core.DeliveryStartedIdle {
		t.Fatalf("restart: %v %v", status, err)
	}
	waitEvent(t, events, core.EventTurnCompleted)
	if srv.dials.Load() != 2 {
		t.Fatalf("expected a second child, got %d dials", srv.dials.Load())
	}
	second := pipe
	waitUntil(t, "second idle release", func() bool { return isClosed(second) })

	// Prewarm keeps the child for the longer prewarm grace only.
	if err := adapter.Prewarm(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	third := pipe
	time.Sleep(100 * time.Millisecond)
	if isClosed(third) {
		t.Fatal("prewarm released before its grace")
	}
	waitUntil(t, "prewarm idle release", func() bool { return isClosed(third) })
	resumes := 0
	for len(srv.calls) > 0 {
		if (<-srv.calls).Method == "thread/resume" {
			resumes++
		}
	}
	if resumes != 3 {
		t.Fatalf("expected one resume per child, got %d", resumes)
	}
}

func TestCodexSharedTransportIsNotReleasedOnIdle(t *testing.T) {
	srv := newScriptedAppServer(defaultTierHandler("ok"))
	adapter := NewVoiceAdapter(srv.dial(false, nil))
	defer adapter.Close()
	adapter.idleGrace = 10 * time.Millisecond
	target := core.BindingTarget{SessionID: tierSession, ConversationID: tierConv}
	emit, events := eventRecorder()
	if _, err := adapter.DeliverTurn(context.Background(), target, tierTurn("77777777-7777-4777-8777-777777777777", "раз", core.PolicySteer), emit); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, events, core.EventTurnCompleted)
	time.Sleep(60 * time.Millisecond)
	adapter.mu.Lock()
	connected := adapter.transport != nil && adapter.resumedThread[tierConv]
	adapter.mu.Unlock()
	if !connected || srv.dials.Load() != 1 {
		t.Fatal("a shared owner connection must stay subscribed")
	}
}

// writeRollout appends Codex rollout lines for one turn.
func writeRollout(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, line := range lines {
		if _, err := f.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

func rolloutTurn(turnID, user string, commentary, final string) []string {
	enc := func(s string) string { raw, _ := json.Marshal(s); return string(raw) }
	lines := []string{
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"` + turnID + `"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":` + enc(user) + `}]}}`,
	}
	if commentary != "" {
		lines = append(lines, `{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"commentary","id":"c-`+turnID[:8]+`","content":[{"type":"output_text","text":`+enc(commentary)+`}]}}`)
	}
	return append(lines,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","id":"f-`+turnID[:8]+`","content":[{"type":"output_text","text":`+enc(final)+`}]}}`,
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"`+turnID+`","last_agent_message":`+enc(final)+`}}`,
	)
}

func setupRollout(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	dir := filepath.Join(home, "sessions", "2026", "12", "12")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-2026-12-12T00-00-00-"+tierConv+".jsonl")
	writeRollout(t, path, `{"type":"session_meta","payload":{"id":"`+tierConv+`"}}`)
	return path
}

func lockedHandler(queueErr map[string]any, queued chan scriptedCall) func(s *scriptedAppServer, call scriptedCall) (any, map[string]any) {
	return func(s *scriptedAppServer, call scriptedCall) (any, map[string]any) {
		switch call.Method {
		case "thread/resume":
			tid, _ := call.Params["threadId"].(string)
			return nil, map[string]any{"code": -32600, "message": "thread " + tid + " already has an active writer"}
		case "thread/queue/add":
			queued <- call
			if queueErr != nil {
				return nil, queueErr
			}
			return map[string]any{"queuedSubmission": map[string]any{"id": "q-1", "clientUserMessageId": call.Params["clientUserMessageId"], "input": call.Params["input"]}}, nil
		case "turn/start":
			return nil, map[string]any{"code": -32600, "message": "must not start a turn on a locked thread"}
		}
		return map[string]any{}, nil
	}
}

func TestCodexLockedThreadQueuesAndRoutesOwnerReply(t *testing.T) {
	for _, observed := range []bool{true, false} {
		t.Run(fmt.Sprintf("passive_observer=%v", observed), func(t *testing.T) {
			rollout := setupRollout(t)
			queued := make(chan scriptedCall, 4)
			srv := newScriptedAppServer(lockedHandler(nil, queued))
			adapter := NewVoiceAdapter(srv.dial(true, nil))
			defer adapter.Close()
			passive := make(chan core.PassiveKeyboardEvent, 16)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			target := core.BindingTarget{SessionID: tierSession, ConversationID: tierConv, Platform: "codex"}
			if observed {
				adapter.SyncObservedBindings(ctx, []core.BindingTarget{target}, func(ev core.PassiveKeyboardEvent) { passive <- ev })
				time.Sleep(200 * time.Millisecond)
			}

			emit, events := eventRecorder()
			turn := tierTurn("88888888-8888-4888-8888-888888888888", "Что с деплоем?", core.PolicySteer)
			turn.InterruptedSpokenPrefix = "Я начал отвечать"
			turn.InterruptedPlayedMs = 900
			status, err := adapter.DeliverTurn(context.Background(), target, turn, emit)
			if status != core.DeliveryStartedIdle {
				t.Fatalf("expected a positive ack for the queued turn, got %v %v", status, err)
			}
			requireDeliveryReason(t, err, "codex_thread_locked_queued")
			call := <-queued
			if call.Params["threadId"] != tierConv || call.Params["clientUserMessageId"] != turn.TurnID || inputText(call) != turn.FormatTurnUserText() {
				t.Fatalf("unexpected thread/queue/add %v", call.Params)
			}
			srv.noCall(t, "turn/start", 10*time.Millisecond)

			// Codex Desktop picks the queued input up and answers in the rollout.
			ownerTurn := "01a26ca9-11dd-7c63-966f-33be44bcd8cb"
			writeRollout(t, rollout, rolloutTurn(ownerTurn, turn.FormatTurnUserText(), "Смотрю пайплайн...", "Деплой зелёный.")...)
			if ev := waitEvent(t, events, core.EventInterTickProgress); ev.Text != "Смотрю пайплайн..." {
				t.Fatalf("unexpected progress %q", ev.Text)
			}
			if ev := waitEvent(t, events, core.EventAssistantDelta); ev.Text != "Деплой зелёный." {
				t.Fatalf("unexpected delta %q", ev.Text)
			}
			if ev := waitEvent(t, events, core.EventTurnCompleted); ev.Text != "Деплой зелёный." {
				t.Fatalf("unexpected completion %q", ev.Text)
			}
			if adapter.hasLockQueued(tierConv) {
				t.Fatal("completed queued turn must be forgotten")
			}

			// A later keyboard turn is voiced exactly once through the passive path.
			keyboardTurn := "01a26ca9-2222-7c63-966f-33be44bcd8cb"
			writeRollout(t, rollout, rolloutTurn(keyboardTurn, "набрал с клавиатуры", "", "Клавиатурный ответ")...)
			if observed {
				var got []core.PassiveKeyboardEvent
				timeout := time.After(3 * time.Second)
				for len(got) < 2 {
					select {
					case ev := <-passive:
						if ev.TurnID == ownerTurn {
							t.Fatalf("queued voice turn voiced again as keyboard: %+v", ev)
						}
						got = append(got, ev)
					case <-timeout:
						t.Fatalf("keyboard turn not voiced: %+v", got)
					}
				}
				if got[1].Kind != core.EventTurnCompleted || got[1].TurnID != keyboardTurn {
					t.Fatalf("unexpected keyboard events %+v", got)
				}
			} else {
				waitUntil(t, "dedicated watcher exit", func() bool {
					adapter.obsMu.Lock()
					defer adapter.obsMu.Unlock()
					return len(adapter.observers) == 0
				})
			}
			select {
			case ev := <-events:
				t.Fatalf("voice sink received an event after completion: %+v", ev)
			case <-time.After(300 * time.Millisecond):
			}
		})
	}
}

func TestCodexLockedThreadQueueFailureAndExpiry(t *testing.T) {
	setupRollout(t)
	target := core.BindingTarget{SessionID: tierSession, ConversationID: tierConv}

	queued := make(chan scriptedCall, 4)
	srv := newScriptedAppServer(lockedHandler(map[string]any{"code": -32601, "message": "private"}, queued))
	adapter := NewVoiceAdapter(srv.dial(true, nil))
	defer adapter.Close()
	emit, _ := eventRecorder()
	status, err := adapter.DeliverTurn(context.Background(), target, tierTurn("99999999-9999-4999-8999-999999999999", "x", core.PolicySteer), emit)
	if status != core.DeliveryRuntimeOffline {
		t.Fatalf("expected runtime_offline, got %v", status)
	}
	requireDeliveryReason(t, err, "codex_thread_resume_failed")
	if adapter.hasLockQueued(tierConv) {
		t.Fatal("failed queue request left a pending turn")
	}

	srv2 := newScriptedAppServer(lockedHandler(nil, make(chan scriptedCall, 4)))
	adapter2 := NewVoiceAdapter(srv2.dial(true, nil))
	defer adapter2.Close()
	adapter2.lockQueueTTL = 100 * time.Millisecond
	emit, events := eventRecorder()
	if status, _ := adapter2.DeliverTurn(context.Background(), target, tierTurn("aaaaaaaa-9999-4999-8999-999999999999", "y", core.PolicySteer), emit); status != core.DeliveryStartedIdle {
		t.Fatalf("expected started_idle, got %v", status)
	}
	waitEvent(t, events, core.EventTurnFailed)
	if adapter2.hasLockQueued(tierConv) {
		t.Fatal("expired queued turn must be forgotten")
	}
}

func TestCodexObserverSkipsVoiceTurnFinishedBeforeTranscriptRead(t *testing.T) {
	rollout := setupRollout(t)
	const voiceAppTurn = "01a26caa-0000-7000-8000-000000000001"
	srv := newScriptedAppServer(func(s *scriptedAppServer, call scriptedCall) (any, map[string]any) {
		switch call.Method {
		case "thread/resume":
			return map[string]any{"thread": map[string]any{"id": tierConv}}, nil
		case "turn/start":
			go func() {
				s.notify("item/agentMessage/delta", map[string]any{"threadId": tierConv, "itemId": "m", "delta": "Быстрый ответ"})
				s.notify("turn/completed", map[string]any{"threadId": tierConv, "turn": map[string]any{"id": voiceAppTurn, "status": "completed"}})
			}()
			return map[string]any{"turn": map[string]any{"id": voiceAppTurn}}, nil
		}
		return map[string]any{}, nil
	})
	adapter := NewVoiceAdapter(srv.dial(false, nil))
	defer adapter.Close()
	passive := make(chan core.PassiveKeyboardEvent, 16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target := core.BindingTarget{SessionID: tierSession, ConversationID: tierConv}
	adapter.SyncObservedBindings(ctx, []core.BindingTarget{target}, func(ev core.PassiveKeyboardEvent) { passive <- ev })
	time.Sleep(200 * time.Millisecond)

	emit, events := eventRecorder()
	if _, err := adapter.DeliverTurn(context.Background(), target, tierTurn("bbbbbbbb-9999-4999-8999-999999999999", "быстро", core.PolicySteer), emit); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, events, core.EventTurnCompleted)
	// The rollout lines of the finished voice turn arrive after its state is gone.
	writeRollout(t, rollout, rolloutTurn(voiceAppTurn, "быстро", "", "Быстрый ответ")...)
	select {
	case ev := <-passive:
		t.Fatalf("voice turn voiced twice: %+v", ev)
	case <-time.After(500 * time.Millisecond):
	}
}

func TestCodexQueuedTurnReleasesIdleStdio(t *testing.T) {
	target := core.BindingTarget{SessionID: tierSession, ConversationID: tierConv}
	srv := newScriptedAppServer(defaultTierHandler("ok"))
	var pipe *releasablePipe
	a := NewVoiceAdapter(srv.dial(true, &pipe))
	defer a.Close()
	a.idleGrace = 40 * time.Millisecond
	if err := a.Prewarm(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	srv.notify("turn/started", map[string]any{"threadId": tierConv, "turn": map[string]any{"id": "kb"}})
	waitUntil(t, "keyboard turn", func() bool { _, foreign, _ := foreignState(a); return foreign })
	emit, events := eventRecorder()
	if status, err := a.DeliverTurn(context.Background(), target, tierTurn(core.NewOperationID(), "next", core.PolicyQueue), emit); err != nil || status != core.DeliveryQueued {
		t.Fatalf("queue: %v %v", status, err)
	}
	srv.notify("turn/completed", map[string]any{"threadId": tierConv, "turn": map[string]any{"id": "kb", "status": "completed"}})
	waitEvent(t, events, core.EventTurnCompleted)
	select {
	case <-pipe.closed:
	case <-time.After(time.Second):
		t.Fatal("idle stdio still holds the writer lock after the queue drained")
	}
}

func TestCodexLockedTurnSurvivesBindingChange(t *testing.T) {
	path := setupRollout(t)
	target := core.BindingTarget{SessionID: tierSession, ConversationID: tierConv}
	srv := newScriptedAppServer(lockedHandler(nil, make(chan scriptedCall, 1)))
	a := NewVoiceAdapter(srv.dial(true, nil))
	defer a.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	passive := make(chan core.PassiveKeyboardEvent, 8)
	a.SyncObservedBindings(ctx, []core.BindingTarget{target}, func(ev core.PassiveKeyboardEvent) { passive <- ev })
	time.Sleep(200 * time.Millisecond) // Allow the passive tailer to find the rollout.
	emit, events := eventRecorder()
	turn := tierTurn(core.NewOperationID(), "status", core.PolicySteer)
	status, err := a.DeliverTurn(context.Background(), target, turn, emit)
	if status != core.DeliveryStartedIdle {
		t.Fatalf("queue: %v %v", status, err)
	}
	// A different keyboard prompt containing the same word must not claim the voice reply.
	writeRollout(t, path, rolloutTurn(core.NewOperationID(), "show status report", "", "typed")...)
	select {
	case ev := <-passive:
		if ev.Text != "typed" {
			t.Fatalf("unexpected keyboard event: %+v", ev)
		}
	case ev := <-events:
		t.Fatalf("keyboard reply misrouted to voice: %+v", ev)
	case <-time.After(3 * time.Second):
		t.Fatal("keyboard turn was dropped")
	}
	lines := rolloutTurn(core.NewOperationID(), turn.Transcript, "working", "done")
	writeRollout(t, path, lines[:3]...)
	waitEvent(t, events, core.EventInterTickProgress)
	cancel()
	a.SyncObservedBindings(context.Background(), nil, nil)
	writeRollout(t, path, lines[3:]...)
	if ev := waitEvent(t, events, core.EventTurnCompleted); ev.Text != "done" {
		t.Fatalf("lost original reply: %+v", ev)
	}
}

func TestCodexSteerClearsBackgroundToolsAndBoundsForegroundToolWait(t *testing.T) {
	target := core.BindingTarget{SessionID: tierSession, ConversationID: tierConv}

	t.Run("background tool cleared on next agentMessage", func(t *testing.T) {
		srv := newScriptedAppServer(defaultTierHandler("Учёл мгновенно"))
		adapter := NewVoiceAdapter(srv.dial(false, nil))
		adapter.steerToolWait = 5 * time.Second
		defer adapter.Close()
		if err := adapter.Prewarm(context.Background(), target); err != nil {
			t.Fatal(err)
		}
		srv.notify("turn/started", map[string]any{"threadId": tierConv, "turn": map[string]any{"id": "kb-bg", "status": "inProgress"}})
		waitUntil(t, "foreign turn", func() bool { id, _, _ := foreignState(adapter); return id == "kb-bg" })
		// Background PTY command starts and never sends item/completed until the end of the session.
		srv.notify("item/started", map[string]any{"threadId": tierConv, "item": map[string]any{"id": "exec-bg", "type": "commandExecution"}})
		waitUntil(t, "background tool tracked", func() bool { return adapter.IsInToolCall(tierConv) })
		// Model moves on to a new commentary/message tick while background PTY stays alive.
		srv.notify("item/started", map[string]any{"threadId": tierConv, "item": map[string]any{"id": "msg-next", "type": "agentMessage", "phase": "commentary"}})
		waitUntil(t, "background tool cleared on fresh tick", func() bool { return !adapter.IsInToolCall(tierConv) })

		started := time.Now()
		emit, events := eventRecorder()
		status, err := adapter.DeliverTurn(context.Background(), target, tierTurn("aaaaaaaa-1111-4111-8111-111111111111", "Быстрый steer", core.PolicySteer), emit)
		if err != nil || status != core.DeliveryInjectedSteer {
			t.Fatalf("expected immediate injected_steer, got %v %v", status, err)
		}
		if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
			t.Fatalf("steer blocked on background tool for %v", elapsed)
		}
		if ev := waitEvent(t, events, core.EventTurnCompleted); ev.Text != "Учёл голосом" {
			t.Fatalf("unexpected completion: %+v", ev)
		}
	})

	t.Run("long foreground tool step does not block steer ACK forever", func(t *testing.T) {
		srv := newScriptedAppServer(defaultTierHandler("После долгой сборки"))
		adapter := NewVoiceAdapter(srv.dial(false, nil))
		adapter.steerToolWait = 35 * time.Millisecond
		defer adapter.Close()
		if err := adapter.Prewarm(context.Background(), target); err != nil {
			t.Fatal(err)
		}
		srv.notify("turn/started", map[string]any{"threadId": tierConv, "turn": map[string]any{"id": "kb-long", "status": "inProgress"}})
		waitUntil(t, "foreign turn", func() bool { id, _, _ := foreignState(adapter); return id == "kb-long" })
		srv.notify("item/started", map[string]any{"threadId": tierConv, "item": map[string]any{"id": "tool-long", "type": "commandExecution"}})
		waitUntil(t, "long tool tracked", func() bool { return adapter.IsInToolCall(tierConv) })

		started := time.Now()
		emit, events := eventRecorder()
		status, err := adapter.DeliverTurn(context.Background(), target, tierTurn("bbbbbbbb-2222-4222-8222-222222222222", "Уточнение во время сборки", core.PolicySteer), emit)
		if err != nil || status != core.DeliveryInjectedSteer {
			t.Fatalf("expected bounded injected_steer, got %v %v", status, err)
		}
		if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
			t.Fatalf("steer ACK blocked for %v", elapsed)
		}
		call := srv.nextCall(t, "turn/steer")
		if call.Params["expectedTurnId"] != "kb-long" {
			t.Fatalf("unexpected steer target: %v", call.Params)
		}
		if ev := waitEvent(t, events, core.EventTurnCompleted); ev.Text != "Учёл голосом" {
			t.Fatalf("unexpected completion: %+v", ev)
		}
	})
}
