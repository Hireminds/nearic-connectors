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
	"strings"
	"sync"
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
			if msg["deliveryStatus"] != "injected_steer" {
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
	if bridge.ConnectionState() != BridgeAuthRevoked {
		t.Fatalf("expected state auth_revoked, got %s", bridge.ConnectionState())
	}
}

func TestCloudOnlySurfacePublishesVoiceWakeCapableFalse(t *testing.T) {
	adapter := &stubVoiceAdapter{kind: AdapterRemoteWebReadonly}
	peers := make(chan *testWsPeer, 1)
	url := startTestBridgeServer(t, 0, func(p *testWsPeer) { peers <- p })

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
	defer cancel()
	go func() { _ = bridge.Run(ctx) }()

	peer := <-peers
	hello := peer.readJSON(t)
	sessions := hello["sessions"].([]any)
	first := sessions[0].(map[string]any)
	if first["voiceWakeCapable"] != false {
		t.Fatalf("expected voiceWakeCapable=false for remote_web_readonly, got %v", first)
	}
}
