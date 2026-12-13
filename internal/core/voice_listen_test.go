package core

import (
	"context"
	"path/filepath"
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

func TestCLIVoiceListenStreamsTurnsAndReconnectsAcrossRestart(t *testing.T) {
	ipcPath := filepath.Join(t.TempDir(), voiceBridgeIPCFileName)
	first, err := newCLIVoiceAdapterAt(ipcPath)
	if err != nil {
		t.Fatal(err)
	}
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
	if status := deliverCLITurn(t, first, InboundVoiceTurn{TargetSessionID: other, Transcript: "чужая"}); status != DeliveryQueued {
		t.Fatalf("turn for another session must queue, got %q", status)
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
	after, err := readVoiceBridgeIPC(ipcPath)
	if err != nil || after.Addr == before.Addr || after.Token == before.Token {
		t.Fatalf("restart must change address and token: %+v %+v %v", before, after, err)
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
	ipcPath := filepath.Join(t.TempDir(), voiceBridgeIPCFileName)
	adapter, err := newCLIVoiceAdapterAt(ipcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	sid, other := NewOperationID(), NewOperationID()
	for _, turn := range []InboundVoiceTurn{
		{TargetSessionID: sid, Transcript: "раз"},
		{TargetSessionID: other, Transcript: "не мне"},
		{TargetSessionID: sid, Transcript: "два"},
	} {
		if status := deliverCLITurn(t, adapter, turn); status != DeliveryQueued {
			t.Fatalf("without subscribers the turn must queue, got %q", status)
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
	ipcPath := filepath.Join(t.TempDir(), voiceBridgeIPCFileName)
	adapter, err := newCLIVoiceAdapterAt(ipcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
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
	a := &CLIVoiceAdapter{activeTurns: map[string]activeCLITurn{}, done: make(chan struct{})}
	sid := NewOperationID()
	a.mu.Lock()
	l := &cliListener{sessionID: sid, seq: a.nextSubscriberSeqLocked(), ch: make(chan CLIVoiceTurn, 2)}
	a.listeners = append(a.listeners, l)
	a.mu.Unlock()
	l.ch <- CLIVoiceTurn{Outcome: "voice_turn", SessionID: sid, Transcript: "buffered"}
	a.removeListener(l, []CLIVoiceTurn{{Outcome: "voice_turn", SessionID: sid, Transcript: "in flight"}})
	var got []string
	for _, item := range a.inbox {
		got = append(got, item.turn.Transcript)
	}
	if strings.Join(got, ",") != "in flight,buffered" || a.HasActiveSubscriber(sid) {
		t.Fatalf("unexpected requeue %v", got)
	}
}

func TestCLIVoiceListenReturnsCallbackError(t *testing.T) {
	ipcPath := filepath.Join(t.TempDir(), voiceBridgeIPCFileName)
	adapter, err := newCLIVoiceAdapterAt(ipcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	sid := NewOperationID()
	deliverCLITurn(t, adapter, InboundVoiceTurn{TargetSessionID: sid, Transcript: "stop"})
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
	select {
	case err := <-errCh:
		if err != stop {
			t.Fatalf("expected callback error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("listen ignored the callback error")
	}
}
