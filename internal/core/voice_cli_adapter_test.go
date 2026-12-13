package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testCLIAdapter(t *testing.T) *CLIVoiceAdapter {
	t.Helper()
	a, err := newCLIVoiceAdapterAt(filepath.Join(t.TempDir(), voiceBridgeIPCFileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func awaitCLIListeners(t *testing.T, a *CLIVoiceAdapter, count int) {
	t.Helper()
	waitForVoiceDaemon(t, "CLI listeners", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.waiters) == count
	})
}

type cliWaitResult struct {
	turn CLIVoiceTurn
	err  error
}

func startCLIWait(ctx context.Context, a *CLIVoiceAdapter, sid string, timeout time.Duration) <-chan cliWaitResult {
	done := make(chan cliWaitResult, 1)
	go func() {
		turn, err := waitVoiceTurnAt(ctx, a.ipcPath, sid, timeout, false)
		done <- cliWaitResult{turn, err}
	}()
	return done
}

func TestVoiceBridgeStandaloneCLIRoundTrip(t *testing.T) {
	for _, platform := range []string{"terminal", "portable"} {
		t.Run(platform, func(t *testing.T) {
			x, q, _ := scenario(t)
			q.Platform, q.Conversation = platform, NewOperationID()
			if platform == "terminal" {
				q.Profile, q.ShellPID = "shell", os.Getpid()
			}
			sid := x.enroll(q, "")["sessionId"].(string)
			x.f.reply = func(map[string]any) (int, any) {
				return 200, RuntimeResult{"outcome": "status", "signedIn": true, "sessionId": sid}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			x.f.Unlock()
			auth, bindings, err := x.r.LoadVoiceBridgeState(ctx, "auto")
			x.f.Lock()
			if err != nil || len(bindings) != 1 || bindings[0].Platform != platform || bindings[0].ConversationID != q.Conversation {
				t.Fatalf("unexpected loaded bindings: count=%d, err=%v", len(bindings), err)
			}

			a := testCLIAdapter(t)
			multi := NewMultiVoiceAdapter(map[string]VoiceRuntimeAdapter{"cli": a})
			peers := make(chan *testWsPeer, 1)
			bridge, err := NewConnectorVoiceBridge(VoiceBridgeOptions{
				Endpoint:     startTestBridgeServer(t, 0, func(p *testWsPeer) { peers <- p }),
				AuthProvider: func(context.Context) (VoiceBridgeAuth, error) { return auth, nil },
				Adapter:      multi, InitialSessions: bindings,
			})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- bridge.Run(ctx) }()
			defer func() {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Errorf("bridge shutdown: %v", err)
				}
			}()
			var peer *testWsPeer
			select {
			case peer = <-peers:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			defer peer.conn.Close()
			_ = peer.conn.SetDeadline(time.Now().Add(5 * time.Second))
			hello := peer.readJSON(t)
			if hello["sessions"].([]any)[0].(map[string]any)["voiceWakeCapable"] != true {
				t.Fatal("CLI binding cannot wake")
			}
			_ = peer.writeJSON(map[string]any{"type": "bridge.ready"})
			deliver := func(id string) map[string]any {
				t.Helper()
				if err := peer.writeJSON(map[string]any{
					"type": "bridge.turn.deliver", "turnId": id, "sessionId": sid, "transcript": "Проверь тесты",
					"interruptedContext": map[string]any{"spokenPrefix": "Начинаю", "playedMs": 850},
				}); err != nil {
					t.Fatal(err)
				}
				return peer.readJSON(t)
			}
			ack := deliver(NewOperationID())
			if ack["deliveryStatus"] != "runtime_offline" || ack["reason"] != "cli_no_waiter" ||
				!strings.Contains(readBridgeLog(t, bridge.logPath), `"reason":"cli_no_waiter"`) {
				t.Fatalf("unexpected offline ACK: %v", ack)
			}
			waiting := startCLIWait(ctx, a, sid, 0)
			awaitCLIListeners(t, a, 1)
			tid := NewOperationID()
			if ack := deliver(tid); ack["deliveryStatus"] != "started_idle" || ack["turnId"] != tid || ack["reason"] != nil {
				t.Fatalf("unexpected ACK: %v", ack)
			}
			got := <-waiting
			if got.err != nil || got.turn.Outcome != "voice_turn" || got.turn.TurnID != tid ||
				got.turn.Transcript != "Проверь тесты" || got.turn.InterruptedSpokenPrefix != "Начинаю" || got.turn.InterruptedPlayedMs != 850 {
				t.Fatalf("unexpected CLI turn: %+v", got)
			}

			// The bridge must preserve voice addressing and then forward a new keyboard turn.
			for _, keyboard := range []bool{false, true} {
				for i, endpoint := range []string{"/progress", "/reply"} {
					res, err := sendVoiceOutboundAt(ctx, a.ipcPath, endpoint, "", sid, "Проверка")
					if err != nil {
						t.Fatal(err)
					}
					if keyboard && i == 0 {
						id := res["turnId"].(string)
						if !channelUUID.MatchString(id) || id == tid {
							t.Fatal("keyboard turn needs its own UUID")
						}
						tid = id
					}
					event := peer.readJSON(t)
					if event["type"] != "bridge.agent.event" || event["turnId"] != tid || res["turnId"] != tid ||
						event["sessionId"] != sid || (event["origin"] == "keyboard") != keyboard || event["seq"] != float64(i+1) {
						t.Fatalf("incorrect event addressing: %v", event)
					}
					if i == 0 && (event["kind"] != "inter_tick_progress" || event["text"] != "Проверка" || res["outcome"] != "progress_sent") {
						t.Fatalf("bad progress: %v", event)
					}
					if i == 1 && (event["kind"] != "turn_completed" || event["fullText"] != "Проверка" || res["outcome"] != "replied") {
						t.Fatalf("bad completion: %v", event)
					}
				}
			}

			// A typed prompt answered with a bare `nearic voice reply` gets a fresh keyboard turn.
			res, err := sendVoiceOutboundAt(ctx, a.ipcPath, "/reply", "", sid, "Привет")
			if err != nil {
				t.Fatal(err)
			}
			event := peer.readJSON(t)
			if event["type"] != "bridge.agent.event" || event["origin"] != "keyboard" || event["kind"] != "turn_completed" ||
				event["sessionId"] != sid || event["fullText"] != "Привет" || event["seq"] != float64(1) ||
				event["turnId"] != res["turnId"] || event["turnId"] == tid || res["outcome"] != "replied" {
				t.Fatalf("bad keyboard reply: %v (%v)", event, res)
			}
		})
	}
}

func TestCLIVoiceWaitCancellationTimeoutAndShutdown(t *testing.T) {
	a := testCLIAdapter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.SyncObservedBindings(ctx, nil, nil)
	sid := NewOperationID()
	if turn, err := waitVoiceTurnAt(ctx, a.ipcPath, sid, 10*time.Millisecond, false); err != nil || turn.Outcome != "timeout" {
		t.Fatalf("expected timeout, got %v %v", turn, err)
	}

	waitCtx, stop := context.WithCancel(ctx)
	waiting := startCLIWait(waitCtx, a, sid, 0)
	awaitCLIListeners(t, a, 1)
	stop()
	if got := <-waiting; !errors.Is(got.err, context.Canceled) {
		t.Fatalf("expected cancellation, got %+v", got)
	}
	awaitCLIListeners(t, a, 0)
	first := startCLIWait(ctx, a, sid, -time.Second)
	second := startCLIWait(ctx, a, NewOperationID(), 0)
	awaitCLIListeners(t, a, 2)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	for _, result := range []cliWaitResult{<-first, <-second} {
		if result.err != nil || result.turn.Outcome != "bridge_stopped" {
			t.Fatalf("expected bridge_stopped, got %+v", result)
		}
	}
}

func TestCLIOnlyQueuesDuringActiveTurnAndSelectsLatestReceived(t *testing.T) {
	a := testCLIAdapter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.SyncObservedBindings(ctx, nil, nil)
	sid, other := NewOperationID(), NewOperationID()
	emitted := make(chan string, 5)
	deliver := func(session string, want VoiceDeliveryStatus) string {
		t.Helper()
		id := NewOperationID()
		status, err := a.DeliverTurn(ctx, BindingTarget{SessionID: session}, InboundVoiceTurn{TurnID: id},
			func(OutboundEventKind, string) { emitted <- id })
		if status != want || (err != nil) != (want == DeliveryRuntimeOffline) {
			t.Fatalf("delivery=%s err=%v, want %s", status, err, want)
		}
		return id
	}
	send := func(endpoint, id, session, want string) {
		t.Helper()
		res, err := sendVoiceOutboundAt(ctx, a.ipcPath, endpoint, id, session, "Ответ")
		if want == "turn_not_found" || want == "session_not_found" {
			if err == nil || res["outcome"] != want {
				t.Fatalf("expected %s: %v, %v", want, res, err)
			}
			return
		}
		if err != nil || res["turnId"] != want {
			t.Fatalf("expected turn %s: %v, %v", want, res, err)
		}
		select {
		case got := <-emitted:
			if got != want {
				t.Fatalf("emitted turn %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}

	wait := startCLIWait(ctx, a, sid, 0)
	awaitCLIListeners(t, a, 1)
	deliver(other, DeliveryRuntimeOffline)
	first := deliver(sid, DeliveryStartedIdle)
	if got := <-wait; got.err != nil || got.turn.TurnID != first {
		t.Fatalf("first wait: %+v", got)
	}
	deliver(other, DeliveryRuntimeOffline)
	second := deliver(sid, DeliveryQueued)
	send("/progress", "", sid, first)
	send("/reply", first, other, "turn_not_found")
	send("/reply", second, "", "turn_not_found")
	send("/reply", "", sid, first)
	send("/reply", first, "", "turn_not_found")
	// The reply opens a short grace window for the next `voice wait`.
	graced := deliver(sid, DeliveryQueued)
	deliver(other, DeliveryRuntimeOffline)
	if got := <-startCLIWait(ctx, a, sid, 0); got.err != nil || got.turn.TurnID != second {
		t.Fatalf("queued wait: %+v", got)
	}
	if got := <-startCLIWait(ctx, a, sid, 0); got.err != nil || got.turn.TurnID != graced {
		t.Fatalf("graced wait: %+v", got)
	}
	wait = startCLIWait(ctx, a, sid, 0)
	awaitCLIListeners(t, a, 1)
	third := deliver(sid, DeliveryStartedIdle)
	if got := <-wait; got.err != nil || got.turn.TurnID != third {
		t.Fatalf("third wait: %+v", got)
	}
	send("/progress", second, "", second)
	send("/reply", "", sid, third)
	send("/reply", second, "", second)
	send("/reply", "", sid, graced)
	send("/reply", "", sid, "session_not_found")

	a.mu.Lock()
	a.activeTurns[first] = activeCLITurn{sessionID: sid, sequence: 100, expiresAt: time.Now().Add(-time.Minute)}
	clear(a.recentUntil) // the listener grace has elapsed
	a.mu.Unlock()
	deliver(sid, DeliveryRuntimeOffline)
	if len(a.inbox) != 0 || len(a.activeTurns) != 0 {
		t.Fatal("offline turns must not be buffered or made active")
	}
}

func TestCLIKeyboardBindingRequiredAndClearedOnSync(t *testing.T) {
	a := testCLIAdapter(t)
	ctx := context.Background()
	sid := NewOperationID()
	target := BindingTarget{SessionID: sid, ConversationID: "chat", Platform: "portable"}
	multi := NewMultiVoiceAdapter(map[string]VoiceRuntimeAdapter{"cli": a})
	unexpected := func(PassiveKeyboardEvent) { t.Error("sent to an unbound session") }
	multi.SyncObservedBindings(ctx, []BindingTarget{target}, nil)
	for _, step := range []string{"no sink", "unknown session", "detached", "unknown turn"} {
		var id string
		want := "session_not_found"
		switch step {
		case "unknown session":
			target.SessionID = NewOperationID()
			multi.SyncObservedBindings(ctx, []BindingTarget{target}, unexpected)
		case "detached":
			multi.SyncObservedBindings(ctx, nil, unexpected)
		case "unknown turn":
			target.SessionID = sid
			multi.SyncObservedBindings(ctx, []BindingTarget{target}, unexpected)
			id, want = NewOperationID(), "turn_not_found"
		}
		res, err := sendVoiceOutboundAt(ctx, a.ipcPath, "/reply", id, sid, "Ответ")
		if err == nil || res["outcome"] != want {
			t.Fatalf("%s: expected %s, got %v %v", step, want, res, err)
		}
	}
}

// A standalone agent replies and then re-arms `voice wait`. A follow-up spoken
// in that gap must be queued for the same session only, never for a session
// that has had no listener.
func TestCLIListenerGraceIsPerSessionAndExpiresHonestly(t *testing.T) {
	a := testCLIAdapter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.SyncObservedBindings(ctx, nil, nil)
	sid, other := NewOperationID(), NewOperationID()
	failed := make(chan string, 4)
	deliver := func(session string, want VoiceDeliveryStatus) string {
		t.Helper()
		id := NewOperationID()
		status, err := a.DeliverTurn(ctx, BindingTarget{SessionID: session}, InboundVoiceTurn{TurnID: id},
			func(kind OutboundEventKind, _ string) {
				if kind == EventTurnFailed {
					failed <- id
				}
			})
		if status != want || (err != nil) != (want == DeliveryRuntimeOffline) {
			t.Fatalf("delivery=%s err=%v, want %s", status, err, want)
		}
		if want == DeliveryRuntimeOffline && !errors.Is(err, errCLINoWaiter) {
			t.Fatalf("offline without cli_no_waiter: %v", err)
		}
		return id
	}

	// Session A listens; session B never had a listener.
	wait := startCLIWait(ctx, a, sid, 0)
	awaitCLIListeners(t, a, 1)
	deliver(other, DeliveryRuntimeOffline)
	first := deliver(sid, DeliveryStartedIdle)
	if got := <-wait; got.err != nil || got.turn.TurnID != first {
		t.Fatalf("first wait: %+v", got)
	}
	if _, err := sendVoiceOutboundAt(ctx, a.ipcPath, "/reply", "", sid, "Готово"); err != nil {
		t.Fatal(err)
	}
	// The owner speaks before the agent re-arms `voice wait`.
	followUp := deliver(sid, DeliveryQueued)
	deliver(other, DeliveryRuntimeOffline)
	if got := <-startCLIWait(ctx, a, sid, 0); got.err != nil || got.turn.TurnID != followUp {
		t.Fatalf("follow-up wait: %+v", got)
	}
	if _, err := sendVoiceOutboundAt(ctx, a.ipcPath, "/reply", followUp, "", "Готово"); err != nil {
		t.Fatal(err)
	}

	// A timed-out wait is re-armed by the agent as well.
	a.mu.Lock()
	clear(a.recentUntil)
	a.mu.Unlock()
	if got := <-startCLIWait(ctx, a, sid, 10*time.Millisecond); got.err != nil || got.turn.Outcome != "timeout" {
		t.Fatalf("expected timeout: %+v", got)
	}
	afterTimeout := deliver(sid, DeliveryQueued)
	if got := <-startCLIWait(ctx, a, sid, 0); got.err != nil || got.turn.TurnID != afterTimeout {
		t.Fatalf("after-timeout wait: %+v", got)
	}
	if _, err := sendVoiceOutboundAt(ctx, a.ipcPath, "/reply", "", sid, "Готово"); err != nil {
		t.Fatal(err)
	}

	// Nobody claims a queued turn: it fails once instead of vanishing.
	orphan := deliver(sid, DeliveryQueued)
	a.mu.Lock()
	for i := range a.inbox {
		a.inbox[i].expiresAt = time.Now().Add(-time.Millisecond)
	}
	a.mu.Unlock()
	a.expireInbox()
	select {
	case got := <-failed:
		if got != orphan {
			t.Fatalf("failed turn %s, want %s", got, orphan)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	a.expireInbox()
	if got := <-startCLIWait(ctx, a, sid, 10*time.Millisecond); got.err != nil || got.turn.Outcome != "timeout" {
		t.Fatalf("expired turn was delivered: %+v", got)
	}

	// After the grace window the session is offline again.
	a.mu.Lock()
	for id := range a.recentUntil {
		a.recentUntil[id] = time.Now().Add(-time.Millisecond)
	}
	a.mu.Unlock()
	deliver(sid, DeliveryRuntimeOffline)
	select {
	case got := <-failed:
		t.Fatalf("unexpected failure event for %s", got)
	default:
	}
}

// http.Server.Shutdown waits for active handlers without cancelling their
// contexts, so Close must release an unbounded wait itself.
func TestCLICloseReleasesUnboundedWaitPromptly(t *testing.T) {
	a := testCLIAdapter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.SyncObservedBindings(ctx, nil, nil)
	waits := []<-chan cliWaitResult{
		startCLIWait(ctx, a, NewOperationID(), 0),
		startCLIWait(ctx, a, NewOperationID(), 0),
	}
	awaitCLIListeners(t, a, len(waits))
	start := time.Now()
	if err := a.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Close stalled for %s on unbounded waits", elapsed)
	}
	for _, wait := range waits {
		if got := <-wait; got.err != nil || got.turn.Outcome != "bridge_stopped" {
			t.Fatalf("expected bridge_stopped, got %+v", got)
		}
	}
	if status, err := a.DeliverTurn(ctx, BindingTarget{SessionID: NewOperationID()},
		InboundVoiceTurn{TurnID: NewOperationID()}, nil); status != DeliveryRuntimeOffline || err == nil {
		t.Fatalf("closed adapter accepted a turn: %s %v", status, err)
	}
}

// Delivery, wait, reply, keyboard events, binding sync and Close share one
// mutex. Sinks run outside it, so a sink that re-enters the adapter (as the
// bridge does through its own lock) cannot deadlock.
func TestCLIAdapterConcurrentUseHasNoLockInversion(t *testing.T) {
	a := testCLIAdapter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sessions := []string{NewOperationID(), NewOperationID(), NewOperationID()}
	targets := make([]BindingTarget, len(sessions))
	for i, sid := range sessions {
		targets[i] = BindingTarget{SessionID: sid, ConversationID: "chat", Platform: "portable"}
	}
	var sink PassiveTurnEventSink
	sink = func(PassiveKeyboardEvent) {
		// Re-entering from the sink would deadlock if it ran under a.mu.
		a.SyncObservedBindings(ctx, targets, sink)
	}
	a.SyncObservedBindings(ctx, targets, sink)
	reenter := func(OutboundEventKind, string) { a.SyncObservedBindings(ctx, targets, sink) }

	done := make(chan struct{})
	var workers []chan struct{}
	spawn := func(fn func(i int)) {
		finished := make(chan struct{})
		workers = append(workers, finished)
		go func() {
			defer close(finished)
			for i := 0; ; i++ {
				select {
				case <-done:
					return
				default:
				}
				fn(i)
			}
		}()
	}
	for _, sid := range sessions {
		sid := sid
		spawn(func(int) { _, _ = waitVoiceTurnAt(ctx, a.ipcPath, sid, 5*time.Millisecond, false) })
		spawn(func(int) {
			_, _ = a.DeliverTurn(ctx, BindingTarget{SessionID: sid}, InboundVoiceTurn{TurnID: NewOperationID()}, reenter)
		})
		spawn(func(i int) {
			endpoint := "/progress"
			if i%2 == 1 {
				endpoint = "/reply"
			}
			_, _ = sendVoiceOutboundAt(ctx, a.ipcPath, endpoint, "", sid, "Шаг")
		})
	}
	spawn(func(int) { a.expireInbox() })
	time.Sleep(300 * time.Millisecond)
	close(done)
	for _, finished := range workers {
		select {
		case <-finished:
		case <-ctx.Done():
			t.Fatal("adapter deadlocked under concurrent use")
		}
	}
	closed := make(chan error, 1)
	go func() { closed <- a.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close deadlocked")
	}
}
