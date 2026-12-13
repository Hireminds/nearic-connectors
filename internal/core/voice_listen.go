package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

// `nearic voice listen` keeps one authenticated loopback connection to the voice-bridge daemon
// and receives every spoken turn for a session as one NDJSON line. Unlike `/wait`, the stream
// stays open after a turn and survives daemon restarts on the client side.

const (
	cliListenKeepalive       = 15 * time.Second
	cliListenIdleTimeout     = 3 * cliListenKeepalive
	cliListenBuffer          = 32
	cliListenMinBackoff      = 100 * time.Millisecond
	cliListenMaxBackoff      = time.Second
	cliListenDiscoveryMaxGap = 15 * time.Second
)

// cliListener is one persistent `/listen` subscriber inside the daemon. seq orders it among
// `/wait` waiters and other listeners so a turn reaches exactly one subscriber, oldest first.
type cliListener struct {
	sessionID    string
	seq          uint64
	ch           chan queuedCLITurn
	disconnected chan struct{}
}

func (a *CLIVoiceAdapter) nextSubscriberSeqLocked() uint64 {
	a.subSeq++
	return a.subSeq
}

// HasActiveSubscriber reports whether a `nearic voice wait` waiter or a `nearic voice listen`
// stream for sessionID is attached right now, so a delivered turn starts immediately.
func (a *CLIVoiceAdapter) HasActiveSubscriber(sessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hasActiveSubscriberLocked(strings.ToLower(strings.TrimSpace(sessionID)))
}

func (a *CLIVoiceAdapter) hasActiveSubscriberLocked(sessionID string) bool {
	for _, w := range a.waiters {
		if w.sessionID == sessionID && w.ctx.Err() == nil {
			return true
		}
	}
	for _, l := range a.listeners {
		if l.sessionID == sessionID {
			return true
		}
	}
	return false
}

// dispatchLocked hands a turn to exactly one subscriber. An attached stream
// moves behind other subscribers after each turn. A full stream leaves room
// for other subscribers, or the inbox retains the turn until a slot opens.
func (a *CLIVoiceAdapter) dispatchLocked(item queuedCLITurn, now time.Time) bool {
	sid := item.turn.SessionID
	var listener *cliListener
	waiter := -1
	for i, w := range a.waiters {
		if w.sessionID == sid && w.ctx.Err() == nil {
			waiter = i
			break // waiters remain in registration order
		}
	}
	for _, l := range a.listeners {
		if l.sessionID == sid && len(l.ch) < cap(l.ch) && (listener == nil || l.seq < listener.seq) {
			listener = l
		}
	}
	if waiter >= 0 && (listener == nil || a.waiters[waiter].seq < listener.seq) {
		w := a.waiters[waiter]
		a.waiters = slices.Delete(a.waiters, waiter, waiter+1)
		a.activateLocked(item.turn, item.emit, now)
		w.ch <- item.turn
		return true
	}
	if listener != nil {
		listener.ch <- item
		listener.seq = a.nextSubscriberSeqLocked()
		return true
	}
	return false
}

// Keep the original event sink with the turn until a client actually receives it.
func (a *CLIVoiceAdapter) drainInboxLocked(sid string, now time.Time) {
	a.inbox = slices.DeleteFunc(a.inbox, func(item queuedCLITurn) bool {
		return item.turn.SessionID == sid && now.Before(item.expiresAt) && a.dispatchLocked(item, now)
	})
}

func (a *CLIVoiceAdapter) disconnectSubscribersLocked(sid string) []queuedCLITurn {
	a.waiters = slices.DeleteFunc(a.waiters, func(w *cliWaiter) bool {
		if w.sessionID != sid {
			return false
		}
		w.ch <- CLIVoiceTurn{Outcome: "session_disconnected"}
		return true
	})
	a.listeners = slices.DeleteFunc(a.listeners, func(l *cliListener) bool {
		if l.sessionID != sid {
			return false
		}
		close(l.disconnected)
		return true
	})
	delete(a.recentUntil, sid)
	// A new conversation may inherit this session ID. Keep explicit turn
	// completions pinned, but never deliver the previous conversation's backlog.
	for id, active := range a.activeTurns {
		if active.sessionID == sid {
			active.detached = true
			a.activeTurns[id] = active
		}
	}
	var failed []queuedCLITurn
	a.inbox = slices.DeleteFunc(a.inbox, func(item queuedCLITurn) bool {
		if item.turn.SessionID != sid {
			return false
		}
		failed = append(failed, item)
		return true
	})
	return failed
}

func (a *CLIVoiceAdapter) removeListener(l *cliListener, undelivered []queuedCLITurn) {
	a.mu.Lock()
	var failed []queuedCLITurn
	defer func() { a.mu.Unlock(); failCLITurns(failed) }()
	i := slices.Index(a.listeners, l)
	if i >= 0 {
		a.listeners = slices.Delete(a.listeners, i, i+1)
		if !a.closed {
			a.markRecentLocked(l.sessionID, time.Now())
		}
	}
	if a.closed {
		return
	}
	for len(l.ch) > 0 {
		undelivered = append(undelivered, <-l.ch)
	}
	if len(undelivered) == 0 {
		return
	}
	if i < 0 {
		failed = undelivered
		return
	}
	now := time.Now()
	for i := range undelivered {
		undelivered[i].expiresAt = now.Add(cliInboxTTL)
	}
	a.inbox = append(undelivered, a.inbox...)
	a.drainInboxLocked(l.sessionID, now)
	time.AfterFunc(cliInboxTTL, a.expireInbox)
}

func (a *CLIVoiceAdapter) handleListen(w http.ResponseWriter, r *http.Request) {
	if !a.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" {
		http.Error(w, "invalid listen request", http.StatusBadRequest)
		return
	}
	sid := strings.ToLower(strings.TrimSpace(req.SessionID))
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		http.Error(w, "closing", http.StatusServiceUnavailable)
		return
	}
	l := &cliListener{sessionID: sid, seq: a.nextSubscriberSeqLocked(), ch: make(chan queuedCLITurn, cliListenBuffer), disconnected: make(chan struct{})}
	a.listeners = append(a.listeners, l)
	a.drainInboxLocked(sid, time.Now())
	a.mu.Unlock()

	var undelivered []queuedCLITurn
	defer func() { a.removeListener(l, undelivered) }()
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if rc.Flush() != nil {
		return
	}
	enc := json.NewEncoder(w)
	keepalive := time.NewTicker(cliListenKeepalive)
	defer keepalive.Stop()
	for {
		select {
		case item := <-l.ch:
			a.mu.Lock()
			if closed := a.closed; closed || !slices.Contains(a.listeners, l) {
				a.mu.Unlock()
				undelivered = append(undelivered, item)
				if !closed {
					_ = enc.Encode(CLIVoiceTurn{Outcome: "session_disconnected"})
				}
				return
			}
			now := time.Now()
			a.pruneLocked(now)
			a.activateLocked(item.turn, item.emit, now)
			a.drainInboxLocked(sid, now)
			a.mu.Unlock()
			if enc.Encode(item.turn) != nil || rc.Flush() != nil {
				a.mu.Lock()
				if _, active := a.activeTurns[item.turn.TurnID]; active {
					delete(a.activeTurns, item.turn.TurnID)
					undelivered = append(undelivered, item)
				}
				a.mu.Unlock()
				return
			}
		case <-keepalive.C:
			if _, err := io.WriteString(w, "\n"); err != nil || rc.Flush() != nil {
				return
			}
		case <-l.disconnected:
			_ = enc.Encode(CLIVoiceTurn{Outcome: "session_disconnected"})
			return
		case <-r.Context().Done():
			return
		case <-a.done:
			return
		}
	}
}

type listenCallbackError struct{ err error }

func (e listenCallbackError) Error() string { return e.err.Error() }
func (e listenCallbackError) Unwrap() error { return e.err }

// ListenVoiceTurnsCLI streams every spoken turn for sessionID to onTurn until ctx ends. It starts
// the voice bridge when needed and transparently reconnects when the daemon restarts or upgrades
// on a new port and token. It returns nil on cancellation and the first error from onTurn.
func ListenVoiceTurnsCLI(ctx context.Context, sessionID string, onTurn func(CLIVoiceTurn) error) error {
	ipcPath, err := voiceBridgeIPCPath()
	if err != nil {
		return err
	}
	return listenVoiceTurnsAt(ctx, ipcPath, sessionID, true, onTurn)
}

func listenVoiceTurnsAt(ctx context.Context, ipcPath, sessionID string, autoStart bool, onTurn func(CLIVoiceTurn) error) error {
	sessionID = strings.ToLower(strings.TrimSpace(sessionID))
	if sessionID == "" {
		return errors.New("missing voice session")
	}
	backoff := cliListenMinBackoff
	for {
		if ctx.Err() != nil {
			return nil
		}
		info, err := waitForVoiceBridgeIPC(ctx, ipcPath, autoStart)
		wait := backoff
		if err != nil {
			// The daemon is absent: retry patiently instead of respawning it in a tight loop.
			if ctx.Err() != nil {
				return nil
			}
			backoff = min(backoff*2, cliListenDiscoveryMaxGap)
			wait = backoff
		} else {
			connected, serr := streamVoiceTurns(ctx, info, sessionID, onTurn)
			if serr == nil {
				return nil // session detached
			}
			var cbErr listenCallbackError
			if errors.As(serr, &cbErr) {
				return cbErr.err
			}
			if connected {
				backoff = cliListenMinBackoff
			}
			wait = backoff
			backoff = min(backoff*2, cliListenMaxBackoff)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// idleWatchReader cancels the stream when not even a keepalive arrived within the idle window,
// which detects a daemon that vanished without closing the connection.
type idleWatchReader struct {
	r     io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (w *idleWatchReader) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	if n > 0 {
		w.timer.Reset(w.idle)
	}
	return n, err
}

func streamVoiceTurns(ctx context.Context, info voiceBridgeIPCInfo, sessionID string, onTurn func(CLIVoiceTurn) error) (bool, error) {
	body, _ := json.Marshal(map[string]any{"sessionId": sessionID})
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://"+info.Addr+"/listen", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+info.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/x-ndjson")
	resp, err := (&http.Client{Timeout: 0}).Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("voice listen failed with HTTP %d", resp.StatusCode)
	}
	watch := &idleWatchReader{r: resp.Body, idle: cliListenIdleTimeout}
	watch.timer = time.AfterFunc(cliListenIdleTimeout, cancel)
	defer watch.timer.Stop()

	dec := json.NewDecoder(watch)
	for {
		var turn CLIVoiceTurn
		if err := dec.Decode(&turn); err != nil {
			return true, err
		}
		if turn.Outcome == "session_disconnected" {
			return true, nil
		}
		if turn.Outcome != "voice_turn" || !strings.EqualFold(turn.SessionID, sessionID) {
			continue
		}
		if err := onTurn(turn); err != nil {
			return true, listenCallbackError{err}
		}
	}
}
