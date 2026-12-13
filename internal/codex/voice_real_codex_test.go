package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

// These tests run the real Codex App Server against a local mock Responses
// API. They are skipped unless NEARIC_CODEX_REAL_BIN names a Codex binary, for
// example:
//
//	NEARIC_CODEX_REAL_BIN=$(command -v codex) go test -run RealCodex -v ./internal/codex/

func realCodexBinary(t *testing.T) string {
	t.Helper()
	bin := strings.TrimSpace(os.Getenv("NEARIC_CODEX_REAL_BIN"))
	if bin == "" {
		t.Skip("set NEARIC_CODEX_REAL_BIN to run against a real Codex App Server")
	}
	return bin
}

// mockResponsesAPI streams a one-message answer that echoes the latest user
// text. A user text containing SLOW holds the answer for a few seconds.
func mockResponsesAPI(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[],"models":[]}`))
			return
		}
		var req struct {
			Input []struct {
				Role    string `json:"role"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		last := ""
		for _, item := range req.Input {
			if item.Role != "user" {
				continue
			}
			for _, c := range item.Content {
				if c.Text != "" {
					last = c.Text
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		id := fmt.Sprintf("resp_%d", time.Now().UnixNano())
		event := func(name string, data map[string]any) {
			data["type"] = name
			raw, _ := json.Marshal(data)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, raw)
			if flusher != nil {
				flusher.Flush()
			}
		}
		event("response.created", map[string]any{"response": map[string]any{"id": id}})
		if strings.Contains(last, "SLOW") {
			select {
			case <-time.After(3 * time.Second):
			case <-r.Context().Done():
				return
			}
		}
		runes := []rune(last)
		if len(runes) > 80 {
			runes = runes[len(runes)-80:]
		}
		text := "ECHO: " + string(runes)
		item := map[string]any{"type": "message", "role": "assistant", "id": "msg_" + id, "status": "completed",
			"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}
		event("response.output_item.added", map[string]any{"output_index": 0, "item": map[string]any{"type": "message", "role": "assistant", "id": "msg_" + id, "status": "in_progress", "content": []any{}}})
		event("response.output_text.delta", map[string]any{"output_index": 0, "content_index": 0, "item_id": "msg_" + id, "delta": text})
		event("response.output_item.done", map[string]any{"output_index": 0, "item": item})
		event("response.completed", map[string]any{"response": map[string]any{"id": id, "usage": map[string]any{
			"input_tokens": 1, "output_tokens": 1, "total_tokens": 2,
			"input_tokens_details": map[string]any{"cached_tokens": 0}, "output_tokens_details": map[string]any{"reasoning_tokens": 0}}}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// rawRPC is a minimal Codex App Server client standing for another app.
type rawRPC struct {
	tr      AppServerTransport
	mu      sync.Mutex
	next    int64
	pending map[int64]chan rawReply
	notes   chan map[string]any
}

type rawReply struct {
	Result json.RawMessage
	Err    *rpcError
}

func newRawRPC(t *testing.T, tr AppServerTransport) *rawRPC {
	t.Helper()
	c := &rawRPC{tr: tr, pending: make(map[int64]chan rawReply), notes: make(chan map[string]any, 4096)}
	t.Cleanup(func() { tr.Close() })
	go func() {
		scanner := bufio.NewScanner(tr)
		scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			var msg struct {
				ID     *int64          `json:"id"`
				Method string          `json:"method"`
				Params map[string]any  `json:"params"`
				Result json.RawMessage `json:"result"`
				Error  *rpcError       `json:"error"`
			}
			if json.Unmarshal(scanner.Bytes(), &msg) != nil {
				continue
			}
			switch {
			case msg.ID != nil && msg.Method == "":
				c.mu.Lock()
				ch := c.pending[*msg.ID]
				delete(c.pending, *msg.ID)
				c.mu.Unlock()
				if ch != nil {
					ch <- rawReply{msg.Result, msg.Error}
				}
			case msg.ID != nil:
				raw, _ := json.Marshal(map[string]any{"id": *msg.ID, "error": map[string]any{"code": -32601, "message": "unsupported"}})
				_, _ = tr.Write(append(raw, '\n'))
			default:
				select {
				case c.notes <- map[string]any{"method": msg.Method, "params": msg.Params}:
				default:
				}
			}
		}
	}()
	return c
}

func (c *rawRPC) call(t *testing.T, method string, params any) (json.RawMessage, *rpcError) {
	t.Helper()
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan rawReply, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	raw, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if _, err := c.tr.Write(append(raw, '\n')); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	select {
	case rep := <-ch:
		return rep.Result, rep.Err
	case <-time.After(30 * time.Second):
		t.Fatalf("%s timed out", method)
		return nil, nil
	}
}

func (c *rawRPC) initialize(t *testing.T) {
	t.Helper()
	if _, err := c.call(t, "initialize", map[string]any{"clientInfo": map[string]any{"name": "nearic_test_owner", "version": "1"}, "capabilities": map[string]any{"experimentalApi": true}}); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	raw, _ := json.Marshal(map[string]any{"method": "initialized"})
	_, _ = c.tr.Write(append(raw, '\n'))
}

func (c *rawRPC) waitNote(t *testing.T, method string, timeout time.Duration, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case n := <-c.notes:
			params, _ := n["params"].(map[string]any)
			if n["method"] == method && (match == nil || match(params)) {
				return params
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", method)
			return nil
		}
	}
}

func turnIDOf(params map[string]any) string {
	turn, _ := params["turn"].(map[string]any)
	id, _ := turn["id"].(string)
	return id
}

func spawnRealStdio(t *testing.T, bin string) *rawRPC {
	t.Helper()
	cmd := exec.Command(bin, "app-server", "--stdio")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c := newRawRPC(t, &stdioProcTransport{cmd: cmd, stdin: stdin, stdout: stdout})
	c.initialize(t)
	return c
}

// realCodexProfile prepares an isolated CODEX_HOME that talks to the mock
// Responses API and contains one thread with a single finished turn.
func realCodexProfile(t *testing.T, bin string) (home, thread string) {
	t.Helper()
	api := mockResponsesAPI(t)
	home = shortSocketDir(t)
	config := `model = "mock-model"
model_provider = "mock"
approval_policy = "never"
sandbox_mode = "read-only"

[model_providers.mock]
name = "mock"
base_url = "` + api.URL + `/v1"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
`
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", home)
	t.Setenv("NEARIC_CODEX_BIN", bin)
	t.Setenv("NEARIC_CODEX_APP_SERVER_URL", "")
	t.Setenv("OPENAI_API_KEY", "")

	setup := spawnRealStdio(t, bin)
	raw, err := setup.call(t, "thread/start", map[string]any{"cwd": home})
	if err != nil {
		t.Fatalf("thread/start: %v", err)
	}
	var started struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if json.Unmarshal(raw, &started) != nil || started.Thread.ID == "" {
		t.Fatalf("unexpected thread/start %s", raw)
	}
	thread = started.Thread.ID
	if _, err := setup.call(t, "turn/start", map[string]any{"threadId": thread, "input": []any{map[string]any{"type": "text", "text": "hello"}}}); err != nil {
		t.Fatalf("turn/start: %v", err)
	}
	setup.waitNote(t, "turn/completed", 30*time.Second, nil)
	setup.tr.Close()
	return home, thread
}

func activeTurnOf(a *VoiceAdapter, convID string) (appTurnID string, foreign bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if st := a.activeByConv[convID]; st != nil {
		return st.appTurnID, st.foreign
	}
	return "", false
}

func TestRealCodexWebSocketUnixAndForeignTurns(t *testing.T) {
	bin := realCodexBinary(t)
	home, thread := realCodexProfile(t, bin)
	sock := filepath.Join(home, "s.sock")
	server := exec.Command(bin, "app-server", "--listen", "unix://"+sock)
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Process.Kill(); _ = server.Wait() })
	waitUntil(t, "app-server socket", func() bool { _, err := os.Stat(sock); return err == nil })
	t.Setenv("NEARIC_CODEX_APP_SERVER_URL", "unix://"+sock)

	adapter := NewVoiceAdapter(func(ctx context.Context) (AppServerTransport, error) { return SpawnAppServerTransport(ctx, "") })
	defer adapter.Close()
	target := core.BindingTarget{SessionID: tierSession, ConversationID: thread}
	ctx := context.Background()
	if err := adapter.Prewarm(ctx, target); err != nil {
		t.Fatalf("prewarm over WebSocket: %v", err)
	}
	adapter.mu.Lock()
	_, isWS := adapter.transport.(*wsTransport)
	adapter.mu.Unlock()
	if !isWS {
		t.Fatal("unix:// to Codex must use WebSocket")
	}

	// 1. Idle voice turn over the shared WebSocket.
	emit, events := eventRecorder()
	started := time.Now()
	status, err := adapter.DeliverTurn(ctx, target, tierTurn("c1c1c1c1-0000-4000-8000-000000000001", "voice idle", core.PolicySteer), emit)
	ack := time.Since(started)
	if err != nil || status != core.DeliveryStartedIdle {
		t.Fatalf("idle delivery: %v %v", status, err)
	}
	if ev := waitEvent(t, events, core.EventTurnCompleted); ev.Text != "ECHO: voice idle" {
		t.Fatalf("unexpected idle reply %q", ev.Text)
	}
	t.Logf("websocket turn/start ack %v", ack)

	// Another client of the same owner types on the keyboard.
	keyboardTr, err := dialAppServerURL(ctx, "unix://"+sock)
	if err != nil {
		t.Fatal(err)
	}
	keyboard := newRawRPC(t, keyboardTr)
	keyboard.initialize(t)
	if _, err := keyboard.call(t, "thread/resume", map[string]any{"threadId": thread, "excludeTurns": true}); err != nil {
		t.Fatalf("keyboard resume: %v", err)
	}
	startKeyboard := func(text string) string {
		t.Helper()
		raw, err := keyboard.call(t, "turn/start", map[string]any{"threadId": thread, "input": []any{map[string]any{"type": "text", "text": text}}})
		if err != nil {
			t.Fatalf("keyboard turn: %v", err)
		}
		var resp struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		_ = json.Unmarshal(raw, &resp)
		waitUntil(t, "foreign turn tracking", func() bool {
			id, foreign := activeTurnOf(adapter, thread)
			return id == resp.Turn.ID && foreign
		})
		return resp.Turn.ID
	}
	isKeyboardTurn := func(id string) func(map[string]any) bool {
		return func(p map[string]any) bool { return turnIDOf(p) == id }
	}

	// 2a. queue: the voice turn starts after the keyboard turn.
	kb := startKeyboard("SLOW keyboard one")
	emit, events = eventRecorder()
	if status, err := adapter.DeliverTurn(ctx, target, tierTurn("c1c1c1c1-0000-4000-8000-000000000002", "voice queued", core.PolicyQueue), emit); err != nil || status != core.DeliveryQueued {
		t.Fatalf("queue: %v %v", status, err)
	}
	done := keyboard.waitNote(t, "turn/completed", 20*time.Second, isKeyboardTurn(kb))
	if turn, _ := done["turn"].(map[string]any); turn["status"] != "completed" {
		t.Fatalf("keyboard turn must finish normally, got %v", turn["status"])
	}
	if ev := waitEvent(t, events, core.EventTurnCompleted); ev.Text != "ECHO: voice queued" {
		t.Fatalf("unexpected queued reply %q", ev.Text)
	}

	// 2b. steer: the voice input joins the running keyboard turn.
	kb = startKeyboard("SLOW keyboard two")
	emit, events = eventRecorder()
	if status, err := adapter.DeliverTurn(ctx, target, tierTurn("c1c1c1c1-0000-4000-8000-000000000003", "voice steer", core.PolicySteer), emit); err != nil || status != core.DeliveryInjectedSteer {
		t.Fatalf("steer: %v %v", status, err)
	}
	if ev := waitEvent(t, events, core.EventTurnCompleted); !strings.Contains(ev.Text, "voice steer") {
		t.Fatalf("steered turn did not answer the voice input: %q", ev.Text)
	}
	keyboard.waitNote(t, "turn/completed", 20*time.Second, isKeyboardTurn(kb))

	// 2c. interrupt: the keyboard turn stops and the voice turn starts.
	kb = startKeyboard("SLOW keyboard three")
	emit, events = eventRecorder()
	if status, err := adapter.DeliverTurn(ctx, target, tierTurn("c1c1c1c1-0000-4000-8000-000000000004", "voice interrupt", core.PolicyInterrupt), emit); err != nil || status != core.DeliveryInterruptedAndStarted {
		t.Fatalf("interrupt: %v %v", status, err)
	}
	done = keyboard.waitNote(t, "turn/completed", 20*time.Second, isKeyboardTurn(kb))
	if turn, _ := done["turn"].(map[string]any); turn["status"] != "interrupted" {
		t.Fatalf("keyboard turn must be interrupted, got %v", turn["status"])
	}
	if ev := waitEvent(t, events, core.EventTurnCompleted); ev.Text != "ECHO: voice interrupt" {
		t.Fatalf("unexpected reply after interrupt %q", ev.Text)
	}
}

func TestRealCodexStdioIdleReleasesWriterLock(t *testing.T) {
	bin := realCodexBinary(t)
	_, thread := realCodexProfile(t, bin)
	adapter := NewVoiceAdapter(func(ctx context.Context) (AppServerTransport, error) { return SpawnAppServerTransport(ctx, "") })
	defer adapter.Close()
	adapter.idleGrace = 700 * time.Millisecond
	target := core.BindingTarget{SessionID: tierSession, ConversationID: thread}
	emit, events := eventRecorder()
	if status, err := adapter.DeliverTurn(context.Background(), target, tierTurn("c2c2c2c2-0000-4000-8000-000000000001", "voice stdio", core.PolicySteer), emit); err != nil || status != core.DeliveryStartedIdle {
		t.Fatalf("stdio delivery: %v %v", status, err)
	}
	if ev := waitEvent(t, events, core.EventTurnCompleted); ev.Text != "ECHO: voice stdio" {
		t.Fatalf("unexpected reply %q", ev.Text)
	}

	other := spawnRealStdio(t, bin)
	if _, rpcErr := other.call(t, "thread/resume", map[string]any{"threadId": thread, "excludeTurns": true}); rpcErr == nil || !isActiveWriterConflict(rpcErr) {
		t.Fatalf("the voice child must still own the thread right after the turn, got %v", rpcErr)
	}
	waitUntil(t, "idle release", func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return adapter.transport == nil
	})
	released := time.Now()
	for {
		_, rpcErr := other.call(t, "thread/resume", map[string]any{"threadId": thread, "excludeTurns": true})
		if rpcErr == nil {
			break
		}
		if time.Since(released) > 5*time.Second {
			t.Fatalf("second process still cannot resume after idle release: %v", rpcErr)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("second process resumed %v after idle release", time.Since(released))
}

func TestRealCodexLockedThreadQueueFallback(t *testing.T) {
	bin := realCodexBinary(t)
	_, thread := realCodexProfile(t, bin)

	// Another app-server owns the thread, like local Codex Desktop.
	owner := spawnRealStdio(t, bin)
	if _, err := owner.call(t, "thread/resume", map[string]any{"threadId": thread, "excludeTurns": true}); err != nil {
		t.Fatalf("owner resume: %v", err)
	}

	adapter := NewVoiceAdapter(func(ctx context.Context) (AppServerTransport, error) { return SpawnAppServerTransport(ctx, "") })
	defer adapter.Close()
	target := core.BindingTarget{SessionID: tierSession, ConversationID: thread, Platform: "codex"}
	passive := make(chan core.PassiveKeyboardEvent, 64)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	adapter.SyncObservedBindings(ctx, []core.BindingTarget{target}, func(ev core.PassiveKeyboardEvent) { passive <- ev })
	time.Sleep(300 * time.Millisecond)

	emit, events := eventRecorder()
	turn := tierTurn("c3c3c3c3-0000-4000-8000-000000000001", "voice to desktop", core.PolicySteer)
	queuedAt := time.Now()
	status, err := adapter.DeliverTurn(context.Background(), target, turn, emit)
	if status != core.DeliveryStartedIdle {
		t.Fatalf("locked delivery: %v %v", status, err)
	}
	requireDeliveryReason(t, err, "codex_thread_locked_queued")

	started := owner.waitNote(t, "turn/started", 20*time.Second, nil)
	pickup := time.Since(queuedAt)
	ownerTurn := turnIDOf(started)
	if ev := waitEvent(t, events, core.EventTurnCompleted); ev.Text != "ECHO: voice to desktop" {
		t.Fatalf("unexpected routed reply %q", ev.Text)
	}
	t.Logf("owner picked the queued voice turn up after %v", pickup)
	time.Sleep(500 * time.Millisecond)
	for len(passive) > 0 {
		if ev := <-passive; strings.EqualFold(ev.TurnID, ownerTurn) || strings.Contains(ev.Text, "voice to desktop") {
			t.Fatalf("queued voice turn voiced twice as keyboard: %+v", ev)
		}
	}
	if adapter.hasLockQueued(thread) {
		t.Fatal("completed queued turn must be forgotten")
	}
}
