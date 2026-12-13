package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func deliverCLITurn(t *testing.T, a *CLIVoiceAdapter, turn InboundVoiceTurn) VoiceDeliveryStatus {
	t.Helper()
	if turn.TurnID == "" {
		turn.TurnID = NewOperationID()
	}
	status, err := a.DeliverTurn(context.Background(), BindingTarget{SessionID: turn.TargetSessionID, Platform: "portable"}, turn, func(OutboundEventKind, string) {})
	if err != nil {
		t.Fatalf("DeliverTurn: %v", err)
	}
	return status
}

func receiveTurn(t *testing.T, turns <-chan CLIVoiceTurn) CLIVoiceTurn {
	t.Helper()
	select {
	case turn := <-turns:
		return turn
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a streamed voice turn")
		return CLIVoiceTurn{}
	}
}

func startTestListener(t *testing.T, ctx context.Context, ipcPath, sessionID string) (<-chan CLIVoiceTurn, <-chan error) {
	t.Helper()
	turns := make(chan CLIVoiceTurn, 32)
	done := make(chan error, 1)
	go func() {
		done <- listenVoiceTurnsAt(ctx, ipcPath, sessionID, false, func(turn CLIVoiceTurn) error {
			turns <- turn
			return nil
		})
	}()
	return turns, done
}

func newTestCLIAdapter(t *testing.T) (*CLIVoiceAdapter, string) {
	t.Helper()
	a := testCLIAdapter(t)
	a.SyncObservedBindings(context.Background(), nil, nil)
	return a, a.ipcPath
}

func TestCLIVoiceListenStreamsTurnsAndReconnectsAcrossRestart(t *testing.T) {
	first, ipcPath := newTestCLIAdapter(t)
	sid, other := NewOperationID(), NewOperationID()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turns, done := startTestListener(t, ctx, ipcPath, sid)
	eventually(t, "listener attached", func() bool { return first.HasActiveSubscriber(sid) })
	if first.HasActiveSubscriber(other) {
		t.Fatal("listener must not subscribe to another session")
	}

	for _, text := range []string{"первая реплика", "вторая реплика", "третья реплика"} {
		if status := deliverCLITurn(t, first, InboundVoiceTurn{TargetSessionID: sid, Transcript: text}); status != DeliveryStartedIdle {
			t.Fatalf("live listener must start the turn, got %q", status)
		}
		if got := receiveTurn(t, turns); got.Transcript != text || got.SessionID != sid || got.Outcome != "voice_turn" {
			t.Fatalf("unexpected turn %+v", got)
		}
	}
	if status, err := first.DeliverTurn(ctx, BindingTarget{SessionID: other}, InboundVoiceTurn{TurnID: NewOperationID()}, nil); status != DeliveryRuntimeOffline || !errors.Is(err, errCLINoWaiter) {
		t.Fatalf("a different session cannot use this listener: %v, %v", status, err)
	}

	before, err := readVoiceBridgeIPC(ipcPath)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := first.Close(); err != nil {
		t.Fatalf("Close with an attached stream: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("Close waited %s for the stream", elapsed)
	}

	// The daemon restarts or upgrades on a new port and token.
	second, err := newCLIVoiceAdapterAt(ipcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	second.SyncObservedBindings(ctx, nil, nil)
	after, err := readVoiceBridgeIPC(ipcPath)
	if err != nil || after.Addr == before.Addr || after.Token == before.Token {
		t.Fatalf("restart must change address and token: %v", err)
	}
	eventually(t, "listener reconnected", func() bool { return second.HasActiveSubscriber(sid) })
	if status := deliverCLITurn(t, second, InboundVoiceTurn{TargetSessionID: sid, Transcript: "после рестарта"}); status != DeliveryStartedIdle {
		t.Fatalf("reconnected listener must start the turn, got %q", status)
	}
	if got := receiveTurn(t, turns); got.Transcript != "после рестарта" {
		t.Fatalf("unexpected turn after restart %+v", got)
	}
	select {
	case got := <-turns:
		t.Fatalf("unexpected extra turn %+v", got)
	default:
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("canceled listen must return nil, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("listen did not stop after cancellation")
	}
	eventually(t, "listener detached", func() bool { return !second.HasActiveSubscriber(sid) })
}

func TestCLIVoiceListenFlushesQueuedTurnsInOrder(t *testing.T) {
	adapter, ipcPath := newTestCLIAdapter(t)
	sid, other := NewOperationID(), NewOperationID()
	adapter.mu.Lock()
	adapter.markRecentLocked(sid, time.Now())
	adapter.markRecentLocked(other, time.Now())
	adapter.mu.Unlock()
	for _, turn := range []InboundVoiceTurn{
		{TargetSessionID: sid, Transcript: "раз"},
		{TargetSessionID: other, Transcript: "не мне"},
		{TargetSessionID: sid, Transcript: "два"},
	} {
		if status := deliverCLITurn(t, adapter, turn); status != DeliveryQueued {
			t.Fatalf("a reconnecting session must queue, got %q", status)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turns, _ := startTestListener(t, ctx, ipcPath, sid)
	if a, b := receiveTurn(t, turns), receiveTurn(t, turns); a.Transcript != "раз" || b.Transcript != "два" {
		t.Fatalf("unexpected backlog order %q %q", a.Transcript, b.Transcript)
	}
	adapter.mu.Lock()
	left := len(adapter.inbox)
	adapter.mu.Unlock()
	if left != 1 {
		t.Fatalf("the other session's turn must stay queued, inbox=%d", left)
	}
}

func TestCLIVoiceDeliversOnceAcrossListenAndWaitInFIFOOrder(t *testing.T) {
	adapter, ipcPath := newTestCLIAdapter(t)
	sid := NewOperationID()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turns, _ := startTestListener(t, ctx, ipcPath, sid)
	eventually(t, "listener attached", func() bool { return adapter.HasActiveSubscriber(sid) })

	waited := make(chan CLIVoiceTurn, 1)
	go func() {
		turn, err := waitVoiceTurnAt(ctx, ipcPath, sid, 10*time.Second, false)
		if err == nil {
			waited <- turn
		}
	}()
	eventually(t, "waiter registered", func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return len(adapter.waiters) == 1
	})

	// The listener subscribed first, then moves behind the waiter after taking a turn.
	deliverCLITurn(t, adapter, InboundVoiceTurn{TargetSessionID: sid, Transcript: "listener"})
	deliverCLITurn(t, adapter, InboundVoiceTurn{TargetSessionID: sid, Transcript: "waiter"})
	if got := receiveTurn(t, turns); got.Transcript != "listener" {
		t.Fatalf("listener got %+v", got)
	}
	select {
	case got := <-waited:
		if got.Transcript != "waiter" {
			t.Fatalf("waiter got %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter did not receive its turn")
	}
	select {
	case got := <-turns:
		t.Fatalf("turn duplicated to the listener: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestCLIVoiceListenerRemovalRequeuesUndeliveredTurns(t *testing.T) {
	a, _ := newTestCLIAdapter(t)
	sid := NewOperationID()
	a.mu.Lock()
	l := &cliListener{sessionID: sid, seq: a.nextSubscriberSeqLocked(), ch: make(chan queuedCLITurn, 2)}
	a.listeners = append(a.listeners, l)
	a.mu.Unlock()
	emitted := make(chan string, 2)
	makeTurn := func(text string) queuedCLITurn {
		return queuedCLITurn{turn: CLIVoiceTurn{Outcome: "voice_turn", SessionID: sid, TurnID: NewOperationID(), Transcript: text}, emit: func(_ OutboundEventKind, _ string) { emitted <- text }}
	}
	l.ch <- makeTurn("buffered")
	a.removeListener(l, []queuedCLITurn{makeTurn("in flight")})
	var got []string
	for _, item := range a.inbox {
		got = append(got, item.turn.Transcript)
	}
	if strings.Join(got, ",") != "in flight,buffered" || a.HasActiveSubscriber(sid) {
		t.Fatalf("unexpected requeue %v", got)
	}
	for _, want := range got {
		turn := a.wait(context.Background(), sid, 100)
		_, emit := a.resolveOutbound("", sid, EventTurnCompleted)
		if emit == nil || turn.Transcript != want {
			t.Fatalf("lost sink on requeue: %+v", turn)
		}
		emit(EventTurnCompleted, "ok")
		if <-emitted != want {
			t.Fatal("wrong sink after requeue")
		}
	}
}

func TestCLIVoiceListenReturnsCallbackError(t *testing.T) {
	adapter, ipcPath := newTestCLIAdapter(t)
	sid := NewOperationID()

	var once sync.Once
	stop := context.Canceled
	errCh := make(chan error, 1)
	go func() {
		errCh <- listenVoiceTurnsAt(context.Background(), ipcPath, sid, false, func(CLIVoiceTurn) error {
			var err error
			once.Do(func() { err = stop })
			return err
		})
	}()
	eventually(t, "callback attached", func() bool { return adapter.HasActiveSubscriber(sid) })
	deliverCLITurn(t, adapter, InboundVoiceTurn{TargetSessionID: sid, Transcript: "stop"})
	select {
	case err := <-errCh:
		if err != stop {
			t.Fatalf("expected callback error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("listen ignored the callback error")
	}
}

func TestListenReconnectQueuesAndResolvesOriginalTurn(t *testing.T) {
	a, ipc := newTestCLIAdapter(t)
	sid := NewOperationID()
	ctx, cancel := context.WithCancel(context.Background())
	_, done := startTestListener(t, ctx, ipc, sid)
	eventually(t, "initial attachment", func() bool { return a.HasActiveSubscriber(sid) })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	eventually(t, "stream detached", func() bool { return !a.HasActiveSubscriber(sid) })
	id := NewOperationID()
	events := make(chan OutboundEventKind, 2)
	status, err := a.DeliverTurn(context.Background(), BindingTarget{SessionID: sid}, InboundVoiceTurn{TurnID: id, Transcript: "during reconnect"}, func(kind OutboundEventKind, _ string) { events <- kind })
	if err != nil || status != DeliveryQueued {
		t.Fatalf("reconnect gap: %s, %v", status, err)
	}
	if _, emit := a.resolveOutbound(id, sid, EventTurnCompleted); emit != nil {
		t.Fatal("queued turn was already active")
	}
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	turns, _ := startTestListener(t, ctx, ipc, sid)
	if got := receiveTurn(t, turns); got.TurnID != id {
		t.Fatalf("wrong turn: %+v", got)
	}
	for _, route := range []struct {
		endpoint string
		want     OutboundEventKind
	}{{"/progress", EventInterTickProgress}, {"/reply", EventTurnCompleted}} {
		out, err := sendVoiceOutboundAt(ctx, ipc, route.endpoint, "", sid, "ok")
		if err != nil || out["turnId"] != id {
			t.Fatalf("outbound: %v %v", out, err)
		}
		select {
		case got := <-events:
			if got != route.want {
				t.Fatalf("wrong event %s", got)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestCLIWaitAndListenStopTogether(t *testing.T) {
	for _, detach := range []bool{false, true} {
		t.Run(map[bool]string{false: "shutdown", true: "detach"}[detach], func(t *testing.T) {
			a, ipc := newTestCLIAdapter(t)
			sid := NewOperationID()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			a.SyncObservedBindings(ctx, []BindingTarget{{SessionID: sid, Platform: "terminal"}}, nil)
			_, done := startTestListener(t, ctx, ipc, sid)
			eventually(t, "attached", func() bool { return a.HasActiveSubscriber(sid) })
			waited := startCLIWait(ctx, a, sid, 0)
			awaitCLIListeners(t, a, 1)
			want := "bridge_stopped"
			if detach {
				want = "session_disconnected"
				a.SyncObservedBindings(ctx, nil, nil)
			} else {
				if err := a.Close(); err != nil {
					t.Fatal(err)
				}

			}
			if got := <-waited; got.err != nil || got.turn.Outcome != want {
				t.Fatalf("wait: %+v", got)
			}
			if !detach {
				cancel()
			} // stop intentional client reconnect after daemon shutdown
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("stream did not stop")
			}
			if a.HasActiveSubscriber(sid) {
				t.Fatal("stale subscriber")
			}
		})
	}
}

func TestCLIRebindingDoesNotTransferPendingVoiceTurns(t *testing.T) {
	ctx := context.Background()
	a, _ := newTestCLIAdapter(t)
	sid, first := NewOperationID(), NewOperationID()
	bind := func(conv string) {
		a.SyncObservedBindings(ctx, []BindingTarget{{SessionID: sid, ConversationID: conv, Platform: "portable"}}, nil)
	}
	bind("first")
	pending := startCLIWait(ctx, a, sid, 0)
	awaitCLIListeners(t, a, 1)
	deliverCLITurn(t, a, InboundVoiceTurn{TurnID: first, TargetSessionID: sid, Transcript: "first"})
	if got := <-pending; got.turn.TurnID != first {
		t.Fatalf("first: %+v", got)
	}
	failed := 0
	status, err := a.DeliverTurn(ctx, BindingTarget{SessionID: sid}, InboundVoiceTurn{TurnID: NewOperationID()}, func(kind OutboundEventKind, _ string) {
		if kind == EventTurnFailed {
			failed++
		}
		a.HasActiveSubscriber(sid) // callbacks must run outside the lock
	})
	if err != nil || status != DeliveryQueued {
		t.Fatalf("queue: %s %v", status, err)
	}
	bind("second")
	if failed != 1 || a.wait(ctx, sid, 5).Outcome != "timeout" {
		t.Fatal("queued turn crossed a rebind")
	}
	if _, emit := a.resolveOutbound("", sid, EventTurnCompleted); emit != nil {
		t.Fatal("new conversation answered previous turn")
	}
	if _, emit := a.resolveOutbound(first, sid, EventTurnCompleted); emit == nil {
		t.Fatal("original explicit completion lost")
	}
}
