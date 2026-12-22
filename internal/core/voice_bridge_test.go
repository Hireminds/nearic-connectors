package core

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stubVoiceAdapter struct {
	kind       AdapterKind
	prewarms   chan BindingTarget
	deliveries chan InboundVoiceTurn
	onDeliver  func(ctx context.Context, target BindingTarget, turn InboundVoiceTurn, emit VoiceTurnEventSink) (VoiceDeliveryStatus, error)
}

func (s *stubVoiceAdapter) AdapterKind() AdapterKind { return s.kind }
func (s *stubVoiceAdapter) Capabilities() []string {
	return []string{"steer_mid_turn", "queue_turn", "interrupt_turn", "live_deltas", "inter_tick_progress"}
}
func (s *stubVoiceAdapter) Prewarm(_ context.Context, target BindingTarget) error {
	if s.prewarms != nil {
		s.prewarms <- target
	}
	return nil
}
func (s *stubVoiceAdapter) DeliverTurn(ctx context.Context, target BindingTarget, turn InboundVoiceTurn, emit VoiceTurnEventSink) (VoiceDeliveryStatus, error) {
	if s.deliveries != nil {
		s.deliveries <- turn
	}
	if s.onDeliver != nil {
		return s.onDeliver(ctx, target, turn, emit)
	}
	emit(EventInterTickProgress, "Открываю тесты...")
	emit(EventAssistantDelta, "Все тесты зелёные.")
	emit(EventTurnCompleted, "Все тесты зелёные.")
	return DeliveryStartedIdle, nil
}

type testWsPeer struct {
	conn    net.Conn
	br      *bufio.Reader
	headers http.Header
	mu      sync.Mutex
}

func (p *testWsPeer) readJSON(t *testing.T) map[string]any {
	t.Helper()
	var head [2]byte
	if _, err := io.ReadFull(p.br, head[:]); err != nil {
		t.Fatalf("read frame head: %v", err)
	}
	masked := (head[1] & 0x80) != 0
	length := uint64(head[1] & 0x7F)
	if length == 126 {
		var ext [2]byte
		_, _ = io.ReadFull(p.br, ext[:])
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	}
	var mask [4]byte
	if masked {
		_, _ = io.ReadFull(p.br, mask[:])
	}
	payload := make([]byte, int(length))
	if _, err := io.ReadFull(p.br, payload); err != nil {
		t.Fatalf("read frame payload: %v", err)
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		t.Fatalf("unmarshal json: %v", err)
	}
	return m
}

func (p *testWsPeer) writeJSON(v any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	raw, _ := json.Marshal(v)
	var head []byte
	head = append(head, 0x81)
	if len(raw) < 126 {
		head = append(head, byte(len(raw)))
	} else {
		head = append(head, 126, byte(len(raw)>>8), byte(len(raw)))
	}
	_, err := p.conn.Write(append(head, raw...))
	return err
}

func (p *testWsPeer) writeClose(code uint16) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var frame [4]byte
	frame[0] = 0x88
	frame[1] = 2
	binary.BigEndian.PutUint16(frame[2:4], code)
	_, _ = p.conn.Write(frame[:])
	_ = p.conn.Close()
}

func startTestBridgeServer(t *testing.T, rejectCode int, onPeer func(p *testWsPeer)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					_ = c.Close()
					return
				}
				if rejectCode != 0 {
					_, _ = c.Write([]byte("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
					_ = c.Close()
					return
				}
				sum := sha1.Sum([]byte(req.Header.Get("Sec-WebSocket-Key") + wsMagicGUID))
				accept := base64.StdEncoding.EncodeToString(sum[:])
				resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n"
				_, _ = c.Write([]byte(resp))
				onPeer(&testWsPeer{conn: c, br: br, headers: req.Header})
			}(conn)
		}
	}()
	return "ws://" + ln.Addr().String() + ConnectorVoiceWSPath
}

func TestVoiceBridgePinsTargetSessionAcrossTransferAndBuffersCompletion(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	sessionA := "5d2f18a0-9e42-4c11-9d4e-0192837465ab"
	sessionB := "7a1c22b1-3d44-4e55-8f66-112233445566"
	turnID := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"

	allowFinish := make(chan struct{})
	adapter := &stubVoiceAdapter{
		kind:       AdapterCodex,
		prewarms:   make(chan BindingTarget, 2),
		deliveries: make(chan InboundVoiceTurn, 2),
		onDeliver: func(_ context.Context, _ BindingTarget, _ InboundVoiceTurn, emit VoiceTurnEventSink) (VoiceDeliveryStatus, error) {
			go func() {
				emit(EventInterTickProgress, "Читаю лог сборки...")
				<-allowFinish
				emit(EventTurnCompleted, "Сборка прошла без ошибок.")
			}()
			return DeliveryInjectedSteer, nil
		},
	}

	peers := make(chan *testWsPeer, 4)
	url := startTestBridgeServer(t, 0, func(p *testWsPeer) {
		peers <- p
	})

	useTestBridgeProfile(t)
	bridge, err := NewConnectorVoiceBridge(VoiceBridgeOptions{
		Endpoint: url,
		AuthProvider: func(context.Context) (VoiceBridgeAuth, error) {
			return VoiceBridgeAuth{BearerToken: "signed-access-token", PrivateKey: priv, KeyID: "key-1"}, nil
		},
		Adapter: adapter,
		InitialSessions: []BridgeSessionBinding{{
			SessionID:        sessionA,
			SourceKey:        "source_key_codex_0001",
			ContextKey:       "context_key_codex_0001",
			ConversationID:   "11111111-2222-3333-4444-555555555555",
			VoiceWakeCapable: true,
		}},
		PendingCompletionTtlMs: 15_000,
		ReconnectMinDelay:      30 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new bridge: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- bridge.Run(ctx) }()

	peer1 := <-peers
	if !strings.HasPrefix(peer1.headers.Get("Signature"), "sig1=:") {
		t.Fatalf("expected Ed25519 signed upgrade header, got %v", peer1.headers)
	}
	hello1 := peer1.readJSON(t)
	if hello1["type"] != "bridge.hello" || hello1["adapter"] != "codex" {
		t.Fatalf("unexpected hello: %v", hello1)
	}
	_ = peer1.writeJSON(map[string]any{"type": "bridge.ready", "acceptedSessions": []string{sessionA}})

	_ = peer1.writeJSON(map[string]any{"type": "bridge.turn.prewarm", "turnId": turnID, "sessionId": sessionA})
	select {
	case pw := <-adapter.prewarms:
		if pw.SessionID != sessionA {
			t.Fatalf("unexpected prewarm target: %v", pw)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for prewarm")
	}

	_ = peer1.writeJSON(map[string]any{
		"type":          "bridge.turn.deliver",
		"turnId":        turnID,
		"sessionId":     sessionA,
		"transcript":    "Добавь проверку схемы",
		"midWorkPolicy": "steer",
		"interruptedContext": map[string]any{
			"previousTurnId": "4f8c2110-1a2b-4c3d-8e9f-1029384756ab",
			"playedMs":       2400,
			"spokenPrefix":   "Я открыл схему",
		},
	})

	delivered := <-adapter.deliveries
	if delivered.InterruptedSpokenPrefix != "Я открыл схему" || delivered.InterruptedPlayedMs != 2400 {
		t.Fatalf("missing interrupted context: %+v", delivered)
	}

	// Read ack + progress (order may interleave depending on goroutine scheduling).
	seenAck, seenProgress := false, false
	for !(seenAck && seenProgress) {
		msg := peer1.readJSON(t)
		switch msg["type"] {
		case "bridge.turn.ack":
			if _, hasReason := msg["reason"]; hasReason || msg["deliveryStatus"] != "injected_steer" {
				t.Fatalf("expected injected_steer ack, got %v", msg)
			}
			seenAck = true
		case "bridge.agent.event":
			if msg["kind"] == "inter_tick_progress" && msg["sessionId"] == sessionA {
				seenProgress = true
			}
		}
	}

	// Simulate mid-turn session transfer away from sessionA -> sessionB AND a socket drop before turn_completed!
	if err := bridge.UpdateBindings([]BridgeSessionBinding{{
		SessionID:        sessionB,
		SourceKey:        "source_key_codex_0001",
		ContextKey:       "context_key_codex_0002",
		ConversationID:   "66666666-7777-8888-9999-000000000000",
		VoiceWakeCapable: true,
	}}); err != nil {
		t.Fatalf("update bindings: %v", err)
	}
	_ = peer1.conn.Close()

	peer2 := <-peers
	_ = peer2.readJSON(t) // bridge.hello on peer2
	close(allowFinish)
	time.Sleep(30 * time.Millisecond)
	_ = peer2.writeJSON(map[string]any{"type": "bridge.ready", "acceptedSessions": []string{sessionB}})

	// Even after transfer to sessionB and reconnect, turn_completed MUST still carry pinned sessionA!
	completed := peer2.readJSON(t)
	if completed["type"] != "bridge.agent.event" || completed["kind"] != "turn_completed" || completed["sessionId"] != sessionA {
		t.Fatalf("expected pinned sessionA turn_completed after reconnect, got %v", completed)
	}

	// Revocation close code 4403 must stop reconnects immediately and transition state to auth_revoked.
	peer2.writeClose(4403)
	select {
	case err := <-done:
		if !errors.Is(err, ErrVoiceAuthRevoked) {
			t.Fatalf("expected ErrVoiceAuthRevoked, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bridge did not stop on 4403 revocation")
	}
	log := readBridgeLog(t, bridge.logPath)
	for _, event := range []string{"bridge.start", "bridge.ws_connected", "bridge.ws_disconnected", "bridge.ready", "bridge.turn_deliver", "bridge.turn_ack", "bridge.agent_event"} {
		if !strings.Contains(log, `"event":"`+event+`"`) {
			t.Errorf("missing event %s", event)
		}
	}
	for _, private := range []string{sessionA, sessionB, turnID, "signed-access-token", "context_key_codex", "source_key_codex", "Добавь", "Я открыл", "Читаю", "Сборка"} {
		if strings.Contains(log, private) {
			t.Errorf("unexpected private data in log: %q", private)
		}
	}
	if !strings.Contains(log, `"acceptedCount":1`) || !strings.Contains(log, `"origin":"voice"`) {
		t.Fatal("missing voice diagnostics")
	}
	if bridge.ConnectionState() != BridgeAuthRevoked {
		t.Fatalf("expected state auth_revoked, got %s", bridge.ConnectionState())
	}
}

func TestCloudOnlySurfacePublishesVoiceWakeCapableFalse(t *testing.T) {
	adapter := &stubVoiceAdapter{kind: AdapterRemoteWebReadonly}
	peers := make(chan *testWsPeer, 1)
	url := startTestBridgeServer(t, 0, func(p *testWsPeer) { peers <- p })

	useTestBridgeProfile(t)
	bridge, err := NewConnectorVoiceBridge(VoiceBridgeOptions{
		Endpoint: url,
		AuthProvider: func(context.Context) (VoiceBridgeAuth, error) {
			return VoiceBridgeAuth{BearerToken: "oauth-token"}, nil
		},
		Adapter: adapter,
		InitialSessions: []BridgeSessionBinding{{
			SessionID:        "5d2f18a0-9e42-4c11-9d4e-0192837465ab",
			SourceKey:        "source_key_web_00001",
			ContextKey:       "context_key_web_00001",
			VoiceWakeCapable: true, // Must be forced false by AdapterRemoteWebReadonly!
		}},
	})
	if err != nil {
		t.Fatalf("new bridge: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = bridge.Run(ctx)
	}()
	defer func() {
		cancel()
		<-runDone
	}()

	peer := <-peers
	hello := peer.readJSON(t)
	sessions := hello["sessions"].([]any)
	first := sessions[0].(map[string]any)
	if first["voiceWakeCapable"] != false {
		t.Fatalf("expected voiceWakeCapable=false for remote_web_readonly, got %v", first)
	}
}

func TestBridgeRefreshesOn401ReassemblesFragmentsAndDiscoversOpaqueAccountSessions(t *testing.T) {
	convUUID := "12345678-1234-4234-8234-1234567890ab"
	sessionID := "5d2f18a0-9e42-4c11-9d4e-0192837465ab"
	sourceKey := mcpOpaqueKey("mcp-source-v1", "grant-abc", "local")
	contextKey := mcpOpaqueKey("mcp-context-v1", sourceKey, convUUID)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var attempts int
	peers := make(chan *testWsPeer, 2)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			attempts++
			attemptNum := attempts
			go func(c net.Conn, n int) {
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					_ = c.Close()
					return
				}
				if n == 1 {
					// Simulate expired access token -> HTTP 401 on first upgrade.
					_, _ = c.Write([]byte("HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
					_ = c.Close()
					return
				}
				if req.Header.Get("Authorization") != "Bearer refreshed-token-2" {
					_, _ = c.Write([]byte("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
					_ = c.Close()
					return
				}
				sum := sha1.Sum([]byte(req.Header.Get("Sec-WebSocket-Key") + wsMagicGUID))
				accept := base64.StdEncoding.EncodeToString(sum[:])
				_, _ = c.Write([]byte(
					"HTTP/1.1 101 Switching Protocols\r\n" +
						"Upgrade: websocket\r\n" +
						"Connection: Upgrade\r\n" +
						"Sec-WebSocket-Accept: " + accept + "\r\n\r\n",
				))
				peers <- &testWsPeer{conn: c, br: br, headers: req.Header}
			}(conn, attemptNum)
		}
	}()

	delivered := make(chan InboundVoiceTurn, 1)
	adapter := &stubVoiceAdapter{
		kind:       AdapterCodex,
		deliveries: delivered,
	}

	var refreshedCalled bool
	useTestBridgeProfile(t)
	bridge, err := NewConnectorVoiceBridge(VoiceBridgeOptions{
		Endpoint: "ws://" + ln.Addr().String(), // empty path -> must default to /connector/v1/voice/bridge
		AuthProvider: func(context.Context) (VoiceBridgeAuth, error) {
			return VoiceBridgeAuth{BearerToken: "expired-token-1"}, nil
		},
		RefreshAuthProvider: func(context.Context) (VoiceBridgeAuth, error) {
			refreshedCalled = true
			return VoiceBridgeAuth{BearerToken: "refreshed-token-2"}, nil
		},
		DiscoverAccountSessions: func(accountSessions []AccountSessionHint) []BridgeSessionBinding {
			return MatchAccountSessionsToLocal("codex", accountSessions, []LocalConversationCandidate{
				{ConversationID: convUUID, ProjectDir: "/tmp"},
			})
		},
		Adapter: adapter,
	})
	if err != nil {
		t.Fatalf("new bridge: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = bridge.Run(ctx)
	}()
	defer func() {
		cancel()
		<-runDone
	}()

	peer := <-peers
	if !refreshedCalled {
		t.Fatal("expected RefreshAuthProvider to be called after HTTP 401")
	}
	initialHello := peer.readJSON(t)
	if len(initialHello["sessions"].([]any)) != 0 {
		t.Fatalf("expected 0 initial sessions before account discovery, got %v", initialHello)
	}

	// Send bridge.ready with accountSessions -> bridge must match opaqueKey locally and re-send bridge.hello!
	_ = peer.writeJSON(map[string]any{
		"type":             "bridge.ready",
		"acceptedSessions": []string{},
		"accountSessions": []map[string]any{{
			"sessionId":  sessionID,
			"sourceKey":  sourceKey,
			"contextKey": contextKey,
		}},
	})
	discoveredHello := peer.readJSON(t)
	discSessions := discoveredHello["sessions"].([]any)
	if len(discSessions) != 1 || discSessions[0].(map[string]any)["sessionId"] != sessionID {
		t.Fatalf("expected discovered session %s in updated bridge.hello, got %v", sessionID, discoveredHello)
	}

	// Deliver a turn split across 2 RFC 6455 fragments (FIN=0 text + FIN=1 continuation) with truncated context!
	deliverJSON, _ := json.Marshal(map[string]any{
		"type":          "bridge.turn.deliver",
		"turnId":        "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d",
		"sessionId":     sessionID,
		"transcript":    "Проверь фрагментацию",
		"midWorkPolicy": "steer",
		"interruptedContext": map[string]any{
			"previousTurnId":     "11111111-2222-4333-8444-555555555555",
			"playedMs":           400,
			"spokenPrefix":       "",
			"wasTruncatedByUser": true,
		},
	})
	part1 := deliverJSON[:40]
	part2 := deliverJSON[40:]
	// Fragment 1: FIN=0, opcode=0x1
	_, _ = peer.conn.Write(append([]byte{0x01, byte(len(part1))}, part1...))
	// Interleaved Ping control frame mid-fragment!
	_, _ = peer.conn.Write([]byte{0x89, 0x00})
	// Fragment 2: FIN=1, opcode=0x0
	if len(part2) < 126 {
		_, _ = peer.conn.Write(append([]byte{0x80, byte(len(part2))}, part2...))
	} else {
		_, _ = peer.conn.Write(append([]byte{0x80, 126, byte(len(part2) >> 8), byte(len(part2))}, part2...))
	}

	gotTurn := <-delivered
	if !gotTurn.InterruptedTruncated || !strings.Contains(gotTurn.FormatTurnUserText(), "перебит владельцем после 0.4 с") {
		t.Fatalf("expected truncated interruption context without prefix, got %q", gotTurn.FormatTurnUserText())
	}

	// Drain outbound frames until turn_completed and verify duplicate `text` is omitted alongside `fullText`.
	for {
		// Skip raw Pong control frame if next frame is opcode 0xA
		var head [2]byte
		if _, err := io.ReadFull(peer.br, head[:]); err != nil {
			t.Fatalf("read frame: %v", err)
		}
		op := head[0] & 0x0F
		masked := (head[1] & 0x80) != 0
		plen := int(head[1] & 0x7F)
		if plen == 126 {
			var ext [2]byte
			_, _ = io.ReadFull(peer.br, ext[:])
			plen = int(binary.BigEndian.Uint16(ext[:]))
		}
		var mask [4]byte
		if masked {
			_, _ = io.ReadFull(peer.br, mask[:])
		}
		payload := make([]byte, plen)
		if plen > 0 {
			_, _ = io.ReadFull(peer.br, payload)
			if masked {
				for i := range payload {
					payload[i] ^= mask[i&3]
				}
			}
		}
		if op == 0xA {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(payload, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if m["type"] == "bridge.agent.event" && m["kind"] == "turn_completed" {
			if m["fullText"] != "Все тесты зелёные." {
				t.Fatalf("unexpected fullText: %v", m)
			}
			if _, hasDupText := m["text"]; hasDupText {
				t.Fatalf("expected turn_completed to omit duplicate text field, got %v", m)
			}
			break
		}
	}
}

func TestMultiAdapterAutoModeLiveSessionSyncAndZeroSessionSelfShutdown(t *testing.T) {
	codexConv := "11111111-1111-4111-8111-111111111111"
	claudeConv := "22222222-2222-4222-8222-222222222222"
	codexSessionID := "aaaa1111-1111-4111-8111-111111111111"
	claudeSessionID := "bbbb2222-2222-4222-8222-222222222222"

	srcCodex := mcpOpaqueKey("mcp-source-v1", "grant-1", "codex")
	ctxCodex := mcpOpaqueKey("mcp-context-v1", srcCodex, codexConv)

	srcClaude := mcpOpaqueKey("mcp-source-v1", "grant-2", "claude")
	ctxClaude := mcpOpaqueKey("mcp-context-v1", srcClaude, "claude-code", claudeConv)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	peers := make(chan *testWsPeer, 2)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					_ = c.Close()
					return
				}
				sum := sha1.Sum([]byte(req.Header.Get("Sec-WebSocket-Key") + wsMagicGUID))
				accept := base64.StdEncoding.EncodeToString(sum[:])
				_, _ = c.Write([]byte(
					"HTTP/1.1 101 Switching Protocols\r\n" +
						"Upgrade: websocket\r\n" +
						"Connection: Upgrade\r\n" +
						"Sec-WebSocket-Accept: " + accept + "\r\n\r\n",
				))
				peers <- &testWsPeer{conn: c, br: br, headers: req.Header}
			}(conn)
		}
	}()

	codexTurns := make(chan InboundVoiceTurn, 2)
	claudeTurns := make(chan InboundVoiceTurn, 2)
	multi := NewMultiVoiceAdapter(map[string]VoiceRuntimeAdapter{
		"codex":  &stubVoiceAdapter{kind: AdapterCodex, deliveries: codexTurns},
		"claude": &stubVoiceAdapter{kind: AdapterClaudeCode, deliveries: claudeTurns},
	})
	if multi.AdapterKind() != AdapterAuto || !IsSurfaceVoiceWakeCapable(multi.AdapterKind()) {
		t.Fatalf("unexpected MultiVoiceAdapter kind/wakeCapable: %v", multi.AdapterKind())
	}

	candidates := []LocalConversationCandidate{
		{ConversationID: codexConv, ProjectDir: "/tmp/codex-proj", Platform: "codex"},
		{ConversationID: claudeConv, ProjectDir: "/tmp/claude-proj", Platform: "claude"},
	}

	zeroCalled := make(chan struct{}, 1)
	useTestBridgeProfile(t)
	bridge, err := NewConnectorVoiceBridge(VoiceBridgeOptions{
		Endpoint: "ws://" + ln.Addr().String() + ConnectorVoiceWSPath,
		AuthProvider: func(context.Context) (VoiceBridgeAuth, error) {
			return VoiceBridgeAuth{BearerToken: "live-token"}, nil
		},
		DiscoverAccountSessions: func(accountSessions []AccountSessionHint) []BridgeSessionBinding {
			return MatchAccountSessionsToLocal("auto", accountSessions, candidates)
		},
		Adapter:              multi,
		ExitWhenZeroSessions: true,
		OnZeroSessions: func() {
			select {
			case zeroCalled <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("new bridge: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- bridge.Run(ctx)
	}()

	peer := <-peers
	hello1 := peer.readJSON(t)
	if hello1["adapter"] != "auto" {
		t.Fatalf("expected adapter=auto, got %v", hello1["adapter"])
	}

	// 1. bridge.ready initially binds only the Codex session on this host.
	_ = peer.writeJSON(map[string]any{
		"type":             "bridge.ready",
		"acceptedSessions": []string{},
		"activeSessionIds": []string{codexSessionID},
		"accountSessions": []map[string]any{
			{"sessionId": codexSessionID, "sourceKey": srcCodex, "contextKey": ctxCodex},
		},
	})
	hello2 := peer.readJSON(t)
	if len(hello2["sessions"].([]any)) != 1 {
		t.Fatalf("expected 1 bound session after bridge.ready, got %v", hello2["sessions"])
	}

	// 2. Live bridge.sessions.sync adds a newly connected Claude Code conversation without restarting the daemon!
	_ = peer.writeJSON(map[string]any{
		"type":             "bridge.sessions.sync",
		"activeSessionIds": []string{codexSessionID, claudeSessionID},
		"accountSessions": []map[string]any{
			{"sessionId": codexSessionID, "sourceKey": srcCodex, "contextKey": ctxCodex},
			{"sessionId": claudeSessionID, "sourceKey": srcClaude, "contextKey": ctxClaude},
		},
	})
	hello3 := peer.readJSON(t)
	if len(hello3["sessions"].([]any)) != 2 {
		t.Fatalf("expected 2 bound sessions after live bridge.sessions.sync, got %v", hello3["sessions"])
	}

	// Deliver one turn to Codex and one turn to Claude through the single unified MultiVoiceAdapter!
	_ = peer.writeJSON(map[string]any{
		"type":       "bridge.turn.deliver",
		"turnId":     "33333333-3333-4333-8333-333333333333",
		"sessionId":  codexSessionID,
		"transcript": "Запусти тесты в Codex",
	})
	select {
	case got := <-codexTurns:
		if got.Transcript != "Запусти тесты в Codex" {
			t.Fatalf("unexpected codex transcript: %s", got.Transcript)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Codex turn delivery")
	}

	_ = peer.writeJSON(map[string]any{
		"type":       "bridge.turn.deliver",
		"turnId":     "44444444-4444-4444-8444-444444444444",
		"sessionId":  claudeSessionID,
		"transcript": "Проверь логи в Claude",
	})
	select {
	case got := <-claudeTurns:
		if got.Transcript != "Проверь логи в Claude" {
			t.Fatalf("unexpected claude transcript: %s", got.Transcript)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Claude turn delivery")
	}

	// Drain acks/completions before simulating remote app disconnect of all sessions.
	deadline := time.Now().Add(2 * time.Second)
	completedCount := 0
	for completedCount < 2 && time.Now().Before(deadline) {
		m := peer.readJSON(t)
		if m["type"] == "bridge.agent.event" && m["kind"] == "turn_completed" {
			completedCount++
		}
	}

	// 3. Owner disconnects all sessions from the mobile/web app -> server pushes empty bridge.sessions.sync -> daemon self-exits 0!
	_ = peer.writeJSON(map[string]any{
		"type":             "bridge.sessions.sync",
		"activeSessionIds": []string{},
		"accountSessions":  []map[string]any{},
	})

	select {
	case runErr := <-runDone:
		if runErr != nil {
			t.Fatalf("expected clean nil exit on 0 remaining sessions, got %v", runErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for bridge.Run to self-exit on 0 bound sessions")
	}

	select {
	case <-zeroCalled:
		log := readBridgeLog(t, bridge.logPath)
		if !strings.Contains(log, `"event":"bridge.sessions_sync"`) || !strings.Contains(log, `"sessionCount":0`) {
			t.Fatal("missing session sync diagnostics")
		}
	default:
		t.Fatal("expected OnZeroSessions hook to run on 0-session self-shutdown")
	}
}

func TestVoiceBridgeAutostartInstallAndUninstall(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("XDG_CONFIG_HOME", tmpHome+"/.config")
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("NEARIC_NO_OS_AUTOSTART", "")

	InstallVoiceBridgeAutostart("/opt/nearic/bin/nearic")
	unitPath := linuxSystemdUserUnitPath()
	plistPath := macLaunchAgentPath()

	if _, err := net.Listen("tcp", "127.0.0.1:0"); err == nil {
		// Verify OS-appropriate autostart file was created and then cleanly removed.
		_, linuxErr := os.Stat(unitPath)
		_, macErr := os.Stat(plistPath)
		if linuxErr != nil && macErr != nil {
			t.Fatalf("expected autostart manifest to be written (linux=%v, mac=%v)", linuxErr, macErr)
		}
		UninstallVoiceBridgeAutostart()
		if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
			t.Fatalf("expected linux systemd unit removed, got %v", err)
		}
		if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
			t.Fatalf("expected mac LaunchAgent plist removed, got %v", err)
		}
	}
}

func TestVoiceBridgeAutostartEnvironment(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/usr/local/bin:/bin")
	t.Setenv("NEARIC_CODEX_BIN", `/A & B/"cli"\codex`)
	t.Setenv("NEARIC_CODEX_APP_SERVER_URL", "unix:///tmp/app%20server")
	plist := renderVoiceLaunchAgent("/test/nearic")
	for _, want := range []string{"<key>EnvironmentVariables</key>", "<key>PATH</key>\n    <string>/usr/bin:/usr/local/bin:/bin:/opt/homebrew/bin</string>",
		"<key>NEARIC_CODEX_BIN</key>\n    <string>/A &amp; B/&quot;cli&quot;\\codex</string>",
		"<key>NEARIC_CODEX_APP_SERVER_URL</key>\n    <string>unix:///tmp/app%20server</string>"} {
		if !strings.Contains(plist, want) {
			t.Errorf("missing plist fragment %q", want)
		}
	}
	unit := renderVoiceSystemdUnit("/test/nearic")
	for _, want := range []string{`Environment="PATH=/usr/bin:/usr/local/bin:/bin"`, `Environment="NEARIC_CODEX_BIN=/A & B/\"cli\"\\codex"`, `Environment="NEARIC_CODEX_APP_SERVER_URL=unix:///tmp/app%%20server"`} {
		if !strings.Contains(unit, want) {
			t.Errorf("missing systemd line %q", want)
		}
	}
	t.Setenv("PATH", "")
	t.Setenv("NEARIC_CODEX_BIN", "")
	t.Setenv("NEARIC_CODEX_APP_SERVER_URL", "")
	if strings.Contains(renderVoiceLaunchAgent("nearic"), "NEARIC_CODEX_") || strings.Contains(renderVoiceSystemdUnit("nearic"), "NEARIC_CODEX_") ||
		!strings.Contains(renderVoiceLaunchAgent("nearic"), "/opt/homebrew/bin:/usr/local/bin") {
		t.Fatal("unexpected empty environment rendering")
	}
}

func TestVoiceBridgeResendsHelloForChangedSession(t *testing.T) {
	for _, source := range []string{"local", "discovered"} {
		t.Run(source, func(t *testing.T) {
			useTestBridgeProfile(t)
			item := BridgeSessionBinding{
				SessionID: NewOperationID(), SourceKey: NewOperationID(), ContextKey: NewOperationID(),
				Platform: "terminal", ConversationID: "current",
			}
			opts := VoiceBridgeOptions{
				Adapter:      &stubVoiceAdapter{kind: AdapterAuto},
				AuthProvider: func(context.Context) (VoiceBridgeAuth, error) { return VoiceBridgeAuth{}, nil },
			}
			if source == "local" {
				opts.InitialSessions = []BridgeSessionBinding{item}
				opts.ReloadLocalSessions = func(context.Context) ([]BridgeSessionBinding, error) {
					return []BridgeSessionBinding{item}, nil
				}
			} else {
				opts.DiscoverAccountSessions = func([]AccountSessionHint) []BridgeSessionBinding {
					return []BridgeSessionBinding{item}
				}
			}
			b, err := NewConnectorVoiceBridge(opts)
			if err != nil {
				t.Fatal(err)
			}
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			_ = server.SetDeadline(time.Now().Add(3 * time.Second))
			ws := &wsClientConn{conn: client}
			peer := &testWsPeer{conn: server, br: bufio.NewReader(server)}
			msg, _ := json.Marshal(map[string]any{
				"type": "bridge.sessions.sync", "accountSessions": []AccountSessionHint{{SessionID: item.SessionID}},
			})
			syncHello := func() {
				t.Helper()
				done := make(chan error, 1)
				go func() { done <- b.handleServerJSON(context.Background(), ws, msg, nil) }()
				hello := peer.readJSON(t)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				session := hello["sessions"].([]any)[0].(map[string]any)
				if hello["type"] != "bridge.hello" || session["sessionId"] != item.SessionID ||
					session["voiceWakeCapable"] != item.VoiceWakeCapable || session["contextKey"] != item.ContextKey ||
					session["platform"] != nil || session["conversationId"] != nil {
					t.Fatalf("invalid re-registration: %v", hello)
				}
			}
			if source == "discovered" {
				syncHello()
			}
			item.VoiceWakeCapable = true
			syncHello()
			item.Platform = "portable"
			syncHello()
			item.ConversationID = "next"
			syncHello()
			item.ContextKey = NewOperationID()
			syncHello()
			item.VoiceWakeCapable = false
			syncHello()

			// An unchanged sync must not write another frame.
			done := make(chan error, 1)
			go func() { done <- b.handleServerJSON(context.Background(), ws, msg, nil) }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("unnecessary hello for unchanged session")
			}
		})
	}
}

func TestVoiceBridgePreservesBindingsAndSurvivesTransientRouteStatusTimeout(t *testing.T) {
	item := BridgeSessionBinding{
		SessionID:        NewOperationID(),
		SourceKey:        NewOperationID(),
		ContextKey:       NewOperationID(),
		Platform:         "codex",
		ConversationID:   NewOperationID(),
		VoiceWakeCapable: true,
	}

	var snapMu sync.Mutex
	currentSnap := VoiceBridgeStateSnapshot{
		Bindings: nil,
		UnresolvedRoutes: []UnresolvedVoiceRoute{{
			SourceKey:  item.SourceKey,
			ContextKey: item.ContextKey,
			Platform:   "codex",
		}},
	}
	var zeroExits atomic.Int32
	turnHold := make(chan struct{})
	turnStarted := make(chan struct{}, 1)

	adapter := &stubVoiceAdapter{
		kind: AdapterAuto,
		onDeliver: func(_ context.Context, _ BindingTarget, _ InboundVoiceTurn, emit VoiceTurnEventSink) (VoiceDeliveryStatus, error) {
			select {
			case turnStarted <- struct{}{}:
			default:
			}
			<-turnHold
			emit(EventTurnCompleted, "done")
			return DeliveryInjectedSteer, nil
		},
	}

	b, err := NewConnectorVoiceBridge(VoiceBridgeOptions{
		Adapter:              adapter,
		AuthProvider:         func(context.Context) (VoiceBridgeAuth, error) { return VoiceBridgeAuth{}, nil },
		InitialSessions:      []BridgeSessionBinding{item},
		ExitWhenZeroSessions: true,
		UnresolvedRetryDelay: 20 * time.Millisecond,
		ReloadLocalSnapshot: func(context.Context) (VoiceBridgeStateSnapshot, error) {
			snapMu.Lock()
			defer snapMu.Unlock()
			return currentSnap, nil
		},
		OnZeroSessions: func() {
			zeroExits.Add(1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	_ = server.SetDeadline(time.Now().Add(4 * time.Second))
	ws := &wsClientConn{conn: client}
	peer := &testWsPeer{conn: server, br: bufio.NewReader(server)}
	b.mu.Lock()
	b.activeWs = ws
	b.state = BridgeReady
	b.mu.Unlock()

	// 1. Start an in-flight turn, then trigger bridge.sessions.sync while route status times out.
	deliverRaw, _ := json.Marshal(map[string]any{
		"type":       "bridge.turn.deliver",
		"turnId":     NewOperationID(),
		"sessionId":  item.SessionID,
		"transcript": "проверь статус",
	})
	if err := b.handleServerJSON(context.Background(), ws, deliverRaw, nil); err != nil {
		t.Fatal(err)
	}
	<-turnStarted

	syncRaw, _ := json.Marshal(map[string]any{
		"type":             "bridge.sessions.sync",
		"activeSessionIds": []string{item.SessionID},
	})
	if err := b.handleServerJSON(context.Background(), ws, syncRaw, nil); err != nil {
		t.Fatalf("transient route timeout must not return ErrVoiceNoBoundSessions: %v", err)
	}

	b.mu.Lock()
	preservedCount := len(b.bindings)
	autoExitArmed := b.shouldAutoExit
	b.mu.Unlock()
	if preservedCount != 1 || autoExitArmed {
		t.Fatalf("expected binding preserved and shouldAutoExit=false, got bindings=%d autoExit=%v", preservedCount, autoExitArmed)
	}

	// 2. Finish the in-flight turn; activeWs must remain open and OnZeroSessions must stay 0.
	close(turnHold)
	ev1 := peer.readJSON(t)
	ev2 := peer.readJSON(t)
	if (ev1["type"] != "bridge.agent.event" && ev2["type"] != "bridge.agent.event") ||
		(ev1["type"] != "bridge.turn.ack" && ev2["type"] != "bridge.turn.ack") {
		t.Fatalf("expected completion event and ack, got %v and %v", ev1, ev2)
	}
	if zeroExits.Load() != 0 {
		t.Fatalf("expected 0 auto-exits, got %d", zeroExits.Load())
	}
}

func TestVoiceBridgeResolvesInitialUnresolvedRoutesInBackground(t *testing.T) {
	serverDone := make(chan struct{})
	defer close(serverDone)
	peers := make(chan *testWsPeer, 2)
	wsURL := startTestBridgeServer(t, 0, func(p *testWsPeer) {
		peers <- p
		<-serverDone
	})

	item := BridgeSessionBinding{
		SessionID:        NewOperationID(),
		SourceKey:        NewOperationID(),
		ContextKey:       NewOperationID(),
		Platform:         "codex",
		ConversationID:   NewOperationID(),
		VoiceWakeCapable: true,
	}

	var snapMu sync.Mutex
	currentSnap := VoiceBridgeStateSnapshot{
		UnresolvedRoutes: []UnresolvedVoiceRoute{{
			SourceKey:  item.SourceKey,
			ContextKey: item.ContextKey,
			Platform:   "codex",
		}},
	}
	var zeroExits atomic.Int32

	b, err := NewConnectorVoiceBridge(VoiceBridgeOptions{
		Endpoint:                wsURL,
		Adapter:                 &stubVoiceAdapter{kind: AdapterAuto},
		AuthProvider:            func(context.Context) (VoiceBridgeAuth, error) { return VoiceBridgeAuth{BearerToken: "ok"}, nil },
		InitialUnresolvedRoutes: currentSnap.UnresolvedRoutes,
		UnresolvedRetryDelay:    20 * time.Millisecond,
		ExitWhenZeroSessions:    true,
		ReloadLocalSnapshot: func(context.Context) (VoiceBridgeStateSnapshot, error) {
			snapMu.Lock()
			defer snapMu.Unlock()
			return currentSnap, nil
		},
		OnZeroSessions: func() {
			zeroExits.Add(1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- b.Run(ctx) }()

	peer := <-peers
	hello0 := peer.readJSON(t)
	if hello0["type"] != "bridge.hello" || len(hello0["sessions"].([]any)) != 0 {
		t.Fatalf("expected initial empty hello while route is unresolved, got %v", hello0)
	}
	if err := peer.writeJSON(map[string]any{"type": "bridge.ready", "acceptedSessions": []any{}}); err != nil {
		t.Fatal(err)
	}
	// Even if server sends bridge.sessions.sync while route is still unresolved, daemon must not exit.
	if err := peer.writeJSON(map[string]any{"type": "bridge.sessions.sync", "activeSessionIds": []string{item.SessionID}}); err != nil {
		t.Fatal(err)
	}

	// Network recovers: background retry resolves item and sends updated bridge.hello.
	snapMu.Lock()
	currentSnap = VoiceBridgeStateSnapshot{Bindings: []BridgeSessionBinding{item}}
	snapMu.Unlock()

	hello1 := peer.readJSON(t)
	if hello1["type"] != "bridge.hello" || len(hello1["sessions"].([]any)) != 1 {
		t.Fatalf("expected background retry to register resolved session, got %v", hello1)
	}
	if zeroExits.Load() != 0 {
		t.Fatalf("unexpected OnZeroSessions during recovery: %d", zeroExits.Load())
	}

	// Genuine unbind afterwards exits cleanly with status nil and invokes OnZeroSessions once.
	snapMu.Lock()
	currentSnap = VoiceBridgeStateSnapshot{}
	snapMu.Unlock()
	if err := peer.writeJSON(map[string]any{"type": "bridge.sessions.sync", "activeSessionIds": []string{}}); err != nil {
		t.Fatal(err)
	}

	select {
	case rerr := <-runDone:
		if rerr != nil {
			t.Fatalf("expected nil clean exit on genuine zero sessions, got %v", rerr)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for genuine zero-session exit")
	}
	if zeroExits.Load() != 1 {
		t.Fatalf("expected OnZeroSessions called once, got %d", zeroExits.Load())
	}
}

func TestCabinetDeliveryRequiresCurrentGenerationAndPreservesResponseRoute(t *testing.T) {
	useTestBridgeProfile(t)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	sid, turn := NewOperationID(), NewOperationID()
	peers := make(chan *testWsPeer, 1)
	url := startTestBridgeServer(t, 0, func(p *testWsPeer) { peers <- p })
	adapter := &stubVoiceAdapter{kind: AdapterAuto, deliveries: make(chan InboundVoiceTurn, 2)}
	bridge, err := NewConnectorVoiceBridge(VoiceBridgeOptions{
		Endpoint: url, Adapter: adapter,
		AuthProvider: func(context.Context) (VoiceBridgeAuth, error) {
			return VoiceBridgeAuth{BearerToken: "test", PrivateKey: priv, KeyID: "k"}, nil
		},
		InitialSessions: []BridgeSessionBinding{{
			SessionID: sid, SourceKey: "source_key_claude_test", ContextKey: "context_key_claude_test",
			ConversationID: NewOperationID(), Platform: "claude", VoiceWakeCapable: true,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bridge.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	peer := <-peers
	hello := peer.readJSON(t)
	header := hello["sessions"].([]any)[0].(map[string]any)
	if hello["adapter"] != "auto" || header["application"] != "Claude Code" || header["canSend"] != true {
		t.Fatalf("wrong capabilities: %v", hello)
	}
	_ = peer.writeJSON(map[string]any{"type": "bridge.ready", "accountSessions": []AccountSessionHint{{SessionID: sid, Generation: 2, SourceKey: "source_key_claude_test", ContextKey: "context_key_claude_test"}}})
	deliver := func(generation int) {
		_ = peer.writeJSON(map[string]any{"type": "bridge.turn.deliver", "origin": "cabinet", "generation": generation, "turnId": turn, "sessionId": sid, "transcript": "Direct input"})
	}
	for _, gen := range []int{0, 1} {
		deliver(gen)
		if got := peer.readJSON(t); got["deliveryStatus"] != "context_mismatch" {
			t.Fatalf("stale: %v", got)
		}
	}
	deliver(2)
	deliver(2)
	var seq int
	for range 4 {
		frame := peer.readJSON(t)
		if frame["turnId"] != turn || frame["sessionId"] != sid {
			t.Fatalf("wrong recipient %+v", frame)
		}
		if frame["type"] == "bridge.turn.ack" && frame["deliveryStatus"] == "started_idle" {
			continue
		}
		seq++
		if frame["type"] != "bridge.agent.event" || frame["generation"] != float64(2) || frame["seq"] != float64(seq) {
			t.Fatalf("event %d: %+v", seq, frame)
		}
	}
	if seq != 3 || len(adapter.deliveries) != 1 {
		t.Fatalf("sent %d times, %d events", len(adapter.deliveries), seq)
	}
}

func TestQuestionAnswerTargetsOnlyItsCurrentConversation(t *testing.T) {
	useTestBridgeProfile(t)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	sid, conv := NewOperationID(), NewOperationID()
	peers := make(chan *testWsPeer, 1)
	url := startTestBridgeServer(t, 0, func(p *testWsPeer) { peers <- p })
	delivered := make(chan BindingTarget, 4)
	adapter := &stubVoiceAdapter{kind: AdapterAuto, onDeliver: func(_ context.Context, target BindingTarget, turn InboundVoiceTurn, _ VoiceTurnEventSink) (VoiceDeliveryStatus, error) {
		delivered <- target
		if turn.FormatTurnUserText() != "Когда?\n«  Завтра  »" || turn.MidWorkPolicy != PolicySteer {
			return DeliveryContextMismatch, nil
		}
		return DeliveryInjectedSteer, nil
	}}
	source, route := "source_key_codex_test", "context_key_codex_test"
	bridge, err := NewConnectorVoiceBridge(VoiceBridgeOptions{
		Endpoint: url, Adapter: adapter,
		AuthProvider: func(context.Context) (VoiceBridgeAuth, error) {
			return VoiceBridgeAuth{BearerToken: "test", PrivateKey: priv, KeyID: "k"}, nil
		},
		InitialSessions: []BridgeSessionBinding{{SessionID: sid, SourceKey: source, ContextKey: route, ConversationID: conv, Platform: "codex", VoiceWakeCapable: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bridge.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	peer := <-peers
	hello := peer.readJSON(t)
	header := hello["sessions"].([]any)[0].(map[string]any)
	caps, _ := json.Marshal(header["capabilities"])
	if header["canSend"] != true || !strings.Contains(string(caps), "question_answers_v1") {
		t.Fatalf("capability missing: %+v", header)
	}
	_ = peer.writeJSON(map[string]any{"type": "bridge.ready", "accountSessions": []AccountSessionHint{{SessionID: sid, Generation: 2, SourceKey: source, ContextKey: route}}})
	frame := map[string]any{"type": "bridge.turn.deliver", "origin": "question", "sessionId": sid, "turnId": NewOperationID(), "questionId": NewOperationID(), "answerId": NewOperationID(), "generation": 2, "midWorkPolicy": "steer", "transcript": "Когда?\n«  Завтра  »"}
	for key, bad := range map[string]any{"generation": 1, "questionId": "", "answerId": "bad", "midWorkPolicy": "interrupt"} {
		saved := frame[key]
		frame[key] = bad
		_ = peer.writeJSON(frame)
		if got := peer.readJSON(t); got["deliveryStatus"] != "context_mismatch" {
			t.Fatalf("accepted malformed %s: %v", key, got)
		}
		frame[key] = saved
	}
	_ = peer.writeJSON(frame)
	if got := peer.readJSON(t); got["deliveryStatus"] != "injected_steer" || got["turnId"] != frame["turnId"] {
		t.Fatalf("wrong ack: %+v", got)
	}
	if target := <-delivered; target.ConversationID != conv || target.SessionID != sid || target.Generation != 2 {
		t.Fatalf("wrong chat: %+v", target)
	}
	// A repeat after a lost connection reports the known result without a second input.
	_ = peer.writeJSON(frame)
	if got := peer.readJSON(t); got["deliveryStatus"] != "injected_steer" || got["turnId"] != frame["turnId"] {
		t.Fatalf("repeat not reported: %+v", got)
	}
	frame["turnId"] = NewOperationID()
	_ = peer.writeJSON(frame)
	// A later invalid turn is a barrier on the ordered input stream.
	frame["generation"] = 0
	_ = peer.writeJSON(frame)
	if got := peer.readJSON(t); got["deliveryStatus"] != "context_mismatch" || len(delivered) != 0 {
		t.Fatalf("duplicate delivered: %+v", got)
	}
}

func TestQuestionAnswerForUnboundSessionIsRetryable(t *testing.T) {
	useTestBridgeProfile(t)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	sid, conv, missing := NewOperationID(), NewOperationID(), NewOperationID()
	peers := make(chan *testWsPeer, 1)
	url := startTestBridgeServer(t, 0, func(p *testWsPeer) { peers <- p })
	delivered := make(chan BindingTarget, 4)
	adapter := &stubVoiceAdapter{kind: AdapterAuto, onDeliver: func(_ context.Context, target BindingTarget, _ InboundVoiceTurn, _ VoiceTurnEventSink) (VoiceDeliveryStatus, error) {
		delivered <- target
		return DeliveryStartedIdle, nil
	}}
	source, route := "source_key_codex_test", "context_key_codex_test"
	bridge, err := NewConnectorVoiceBridge(VoiceBridgeOptions{
		Endpoint: url, Adapter: adapter,
		AuthProvider: func(context.Context) (VoiceBridgeAuth, error) {
			return VoiceBridgeAuth{BearerToken: "test", PrivateKey: priv, KeyID: "k"}, nil
		},
		InitialSessions: []BridgeSessionBinding{{SessionID: sid, SourceKey: source, ContextKey: route, ConversationID: conv, Platform: "codex", VoiceWakeCapable: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bridge.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	peer := <-peers
	hello := peer.readJSON(t)
	if id, _ := hello["bridgeInstanceId"].(string); !channelUUID.MatchString(id) {
		t.Fatalf("bridge instance missing: %+v", hello)
	}
	_ = peer.writeJSON(map[string]any{"type": "bridge.ready", "accountSessions": []AccountSessionHint{{SessionID: sid, Generation: 2, SourceKey: source, ContextKey: route}}})
	answerID := NewOperationID()
	frame := map[string]any{"type": "bridge.turn.deliver", "origin": "question", "sessionId": missing, "turnId": NewOperationID(), "questionId": NewOperationID(), "answerId": answerID, "generation": 2, "midWorkPolicy": "steer", "transcript": "Когда?\nЗавтра"}
	_ = peer.writeJSON(frame)
	if got := peer.readJSON(t); got["deliveryStatus"] != "runtime_offline" || got["reason"] != "binding_missing" || got["turnId"] != frame["turnId"] {
		t.Fatalf("missing binding must stay retryable: %+v", got)
	}
	// The refused attempt is not remembered, so the bound session still receives it.
	frame["sessionId"] = sid
	_ = peer.writeJSON(frame)
	if got := peer.readJSON(t); got["deliveryStatus"] != "started_idle" || got["turnId"] != frame["turnId"] {
		t.Fatalf("bound answer not delivered: %+v", got)
	}
	if target := <-delivered; target.SessionID != sid || target.ConversationID != conv || len(delivered) != 0 {
		t.Fatalf("wrong delivery: %+v", target)
	}
}

func TestBridgeProactivelyReportsArchivedCodexSessionOnMove(t *testing.T) {
	useTestBridgeProfile(t)
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CODEX_THREAD_ID", "")

	sessionsDir := filepath.Join(codexHome, "sessions", "2026", "12", "22")
	archivedDir := filepath.Join(codexHome, "archived_sessions")
	if err := os.MkdirAll(sessionsDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(archivedDir, 0700); err != nil {
		t.Fatal(err)
	}

	localSid, localConv := NewOperationID(), NewOperationID()
	discSid, discConv := NewOperationID(), NewOperationID()
	localRollout := filepath.Join(sessionsDir, "rollout-2026-12-22T10-00-00-"+localConv+".jsonl")
	discRollout := filepath.Join(sessionsDir, "rollout-2026-12-22T10-01-00-"+discConv+".jsonl")
	if err := os.WriteFile(localRollout, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(discRollout, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}

	localSrc, localCtx := "source_key_local_arch1", "context_key_local_arch1"
	discSrc := mcpOpaqueKey("mcp-source-v1", "grant-disc-arch", "codex")
	discCtx := mcpOpaqueKey("mcp-context-v1", discSrc, discConv)

	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	peers := make(chan *testWsPeer, 1)
	url := startTestBridgeServer(t, 0, func(p *testWsPeer) { peers <- p })
	adapter := &stubVoiceAdapter{kind: AdapterAuto}
	bridge, err := NewConnectorVoiceBridge(VoiceBridgeOptions{
		Endpoint: url,
		Adapter:  adapter,
		AuthProvider: func(context.Context) (VoiceBridgeAuth, error) {
			return VoiceBridgeAuth{BearerToken: "test", PrivateKey: priv, KeyID: "k"}, nil
		},
		DiscoverAccountSessions: func(accountSessions []AccountSessionHint) []BridgeSessionBinding {
			return MatchAccountSessionsToLocal("auto", accountSessions, ScanLocalConversations("auto"))
		},
		DiscoverArchivedSessions: func(accountSessions []AccountSessionHint) []BridgeSessionBinding {
			return MatchAccountSessionsToLocal("auto", accountSessions, ScanArchivedConversations("auto"))
		},
		CheckLocalArchived: func() map[string]bool {
			return ArchivedConversationSet("auto")
		},
		ArchiveCheckInterval: 20 * time.Millisecond,
		InitialSessions: []BridgeSessionBinding{{
			SessionID: localSid, SourceKey: localSrc, ContextKey: localCtx,
			ConversationID: localConv, Platform: "codex", VoiceWakeCapable: true,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bridge.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	peer := <-peers
	_ = peer.readJSON(t) // initial bridge.hello
	_ = peer.writeJSON(map[string]any{
		"type":             "bridge.ready",
		"acceptedSessions": []string{localSid},
		"activeSessionIds": []string{localSid, discSid},
		"accountSessions": []AccountSessionHint{
			{SessionID: localSid, SourceKey: localSrc, ContextKey: localCtx, Generation: 1},
			{SessionID: discSid, SourceKey: discSrc, ContextKey: discCtx, Generation: 2},
		},
	})
	// Discovered session triggers updated bridge.hello with both sessions.
	hello2 := peer.readJSON(t)
	if hello2["type"] != "bridge.hello" || len(hello2["sessions"].([]any)) != 2 {
		t.Fatalf("expected updated bridge.hello with 2 sessions, got %+v", hello2)
	}

	// Move both rollouts from sessions/ to archived_sessions/ (.jsonl and .jsonl.zst).
	if err := os.Rename(localRollout, filepath.Join(archivedDir, "rollout-2026-12-22T10-00-00-"+localConv+".jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(discRollout, filepath.Join(archivedDir, "rollout-2026-12-22T10-01-00-"+discConv+".jsonl.zst")); err != nil {
		t.Fatal(err)
	}

	archivedFrames := make(map[string]map[string]any)
	sawEmptyHello := false
	for len(archivedFrames) < 2 || !sawEmptyHello {
		frame := peer.readJSON(t)
		switch frame["type"] {
		case "bridge.session.archived":
			sid, _ := frame["sessionId"].(string)
			archivedFrames[sid] = frame
		case "bridge.hello":
			if sessions, _ := frame["sessions"].([]any); len(sessions) == 0 {
				sawEmptyHello = true
			}
		}
	}
	if got := archivedFrames[localSid]; got["sourceKey"] != localSrc || got["contextKey"] != localCtx {
		t.Fatalf("unexpected local archived notice: %+v", got)
	}
	if got := archivedFrames[discSid]; got["sourceKey"] != discSrc || got["contextKey"] != discCtx {
		t.Fatalf("unexpected discovered archived notice: %+v", got)
	}

	// Deduplication: wait >3 intervals and send a barrier via bridge.sessions.sync — no duplicate archive frames.
	time.Sleep(80 * time.Millisecond)
	_ = peer.writeJSON(map[string]any{
		"type":             "bridge.sessions.sync",
		"activeSessionIds": []string{},
		"accountSessions":  []AccountSessionHint{},
	})
	_ = peer.conn.SetReadDeadline(time.Now().Add(120 * time.Millisecond))
	for {
		var frame map[string]any
		line, err := peer.readRawTimeout()
		if err != nil {
			break
		}
		if json.Unmarshal(line, &frame) == nil && frame["type"] == "bridge.session.archived" {
			t.Fatalf("duplicate bridge.session.archived emitted: %+v", frame)
		}
	}
}

func (p *testWsPeer) readRawTimeout() ([]byte, error) {
	var head [2]byte
	if _, err := io.ReadFull(p.br, head[:]); err != nil {
		return nil, err
	}
	plen := int(head[1] & 0x7F)
	if plen == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(p.br, ext[:]); err != nil {
			return nil, err
		}
		plen = int(binary.BigEndian.Uint16(ext[:]))
	}
	var mask [4]byte
	if (head[1] & 0x80) != 0 {
		if _, err := io.ReadFull(p.br, mask[:]); err != nil {
			return nil, err
		}
	}
	payload := make([]byte, plen)
	if _, err := io.ReadFull(p.br, payload); err != nil {
		return nil, err
	}
	if (head[1] & 0x80) != 0 {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	return payload, nil
}

func TestBridgeReactiveDeliverySessionArchivedEmitsAckAndSessionArchived(t *testing.T) {
	useTestBridgeProfile(t)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	sid, conv, turnID := NewOperationID(), NewOperationID(), NewOperationID()
	source, route := "source_key_reactive_1", "context_key_reactive_1"
	peers := make(chan *testWsPeer, 1)
	url := startTestBridgeServer(t, 0, func(p *testWsPeer) { peers <- p })
	adapter := &stubVoiceAdapter{
		kind: AdapterCodex,
		onDeliver: func(context.Context, BindingTarget, InboundVoiceTurn, VoiceTurnEventSink) (VoiceDeliveryStatus, error) {
			return DeliverySessionArchived, errors.New("session is archived")
		},
	}
	bridge, err := NewConnectorVoiceBridge(VoiceBridgeOptions{
		Endpoint: url,
		Adapter:  adapter,
		AuthProvider: func(context.Context) (VoiceBridgeAuth, error) {
			return VoiceBridgeAuth{BearerToken: "test", PrivateKey: priv, KeyID: "k"}, nil
		},
		InitialSessions: []BridgeSessionBinding{{
			SessionID: sid, SourceKey: source, ContextKey: route,
			ConversationID: conv, Platform: "codex", VoiceWakeCapable: true,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bridge.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	peer := <-peers
	_ = peer.readJSON(t) // bridge.hello
	_ = peer.writeJSON(map[string]any{
		"type":             "bridge.ready",
		"acceptedSessions": []string{sid},
		"activeSessionIds": []string{sid},
		"accountSessions":  []AccountSessionHint{{SessionID: sid, SourceKey: source, ContextKey: route, Generation: 3}},
	})

	_ = peer.writeJSON(map[string]any{
		"type":          "bridge.turn.deliver",
		"origin":        "question",
		"sessionId":     sid,
		"turnId":        turnID,
		"questionId":    NewOperationID(),
		"answerId":      NewOperationID(),
		"generation":    3,
		"midWorkPolicy": "steer",
		"transcript":    "Вопрос Nearic: Статус?\nОтвет владельца: «Ок»",
	})

	ack := peer.readJSON(t)
	if ack["type"] != "bridge.turn.ack" || ack["deliveryStatus"] != "session_archived" ||
		ack["reason"] != "session_archived" || ack["turnId"] != turnID || ack["sessionId"] != sid {
		t.Fatalf("unexpected reactive archive ack: %+v", ack)
	}
	archived := peer.readJSON(t)
	if archived["type"] != "bridge.session.archived" || archived["sessionId"] != sid ||
		archived["sourceKey"] != source || archived["contextKey"] != route {
		t.Fatalf("unexpected reactive bridge.session.archived: %+v", archived)
	}
	helloAfter := peer.readJSON(t)
	if helloAfter["type"] != "bridge.hello" || len(helloAfter["sessions"].([]any)) != 0 {
		t.Fatalf("expected updated bridge.hello with 0 sessions after archive, got %+v", helloAfter)
	}
}
