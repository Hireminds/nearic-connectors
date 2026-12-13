package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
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
	sessionID string
	seq       uint64
	ch        chan CLIVoiceTurn
}

func cliSubscriberMatches(subscriber, sessionID string) bool {
	return subscriber == "" || strings.EqualFold(subscriber, sessionID)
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
		if cliSubscriberMatches(w.sessionID, sessionID) {
			return true
		}
	}
	for _, l := range a.listeners {
		if cliSubscriberMatches(l.sessionID, sessionID) {
			return true
		}
	}
	return false
}

// dispatchLocked hands turn to the longest-waiting matching subscriber exactly once. A one-shot
// waiter leaves the queue; a persistent listener moves to the back, so subscribers of one session
// are served in FIFO order. It reports false when nobody could take the turn.
func (a *CLIVoiceAdapter) dispatchLocked(turn CLIVoiceTurn) bool {
	skipped := map[*cliListener]bool{}
	for {
		waiterIdx, listenerIdx := -1, -1
		var best uint64
		for i, w := range a.waiters {
			if cliSubscriberMatches(w.sessionID, turn.SessionID) && (waiterIdx < 0 && listenerIdx < 0 || w.seq < best) {
				waiterIdx, listenerIdx, best = i, -1, w.seq
			}
		}
		for i, l := range a.listeners {
			if skipped[l] || !cliSubscriberMatches(l.sessionID, turn.SessionID) {
				continue
			}
			if waiterIdx < 0 && listenerIdx < 0 || l.seq < best {
				waiterIdx, listenerIdx, best = -1, i, l.seq
			}
		}
		switch {
		case waiterIdx >= 0:
			w := a.waiters[waiterIdx]
			a.waiters = append(a.waiters[:waiterIdx], a.waiters[waiterIdx+1:]...)
			select {
			case w.ch <- turn:
				return true
			default:
			}
		case listenerIdx >= 0:
			l := a.listeners[listenerIdx]
			select {
			case l.ch <- turn:
				l.seq = a.nextSubscriberSeqLocked()
				return true
			default:
				skipped[l] = true // A stalled reader must not lose or block the turn.
			}
		default:
			return false
		}
	}
}

// requeueLocked offers undelivered turns to another live subscriber, otherwise returns them to
// the front of the inbox in their original order.
func (a *CLIVoiceAdapter) requeueLocked(turns []CLIVoiceTurn) {
	expires := time.Now().UTC().Add(cliInboxTTL)
	var front []queuedCLITurn
	for _, turn := range turns {
		if !a.closed && a.dispatchLocked(turn) {
			continue
		}
		front = append(front, queuedCLITurn{turn: turn, expiresAt: expires})
	}
	if len(front) > 0 {
		a.inbox = append(front, a.inbox...)
	}
}

func (a *CLIVoiceAdapter) removeListener(l *cliListener, undelivered []CLIVoiceTurn) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, item := range a.listeners {
		if item == l {
			a.listeners = append(a.listeners[:i], a.listeners[i+1:]...)
			break
		}
	}
	for drained := false; !drained; {
		select {
		case turn := <-l.ch:
			undelivered = append(undelivered, turn)
		default:
			drained = true
		}
	}
	a.requeueLocked(undelivered)
}

func (a *CLIVoiceAdapter) handleListen(w http.ResponseWriter, r *http.Request) {
	if !a.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
	sid := strings.ToLower(strings.TrimSpace(req.SessionID))

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		http.Error(w, "closing", http.StatusServiceUnavailable)
		return
	}
	a.pruneLocked(time.Now().UTC())
	var backlog []CLIVoiceTurn
	kept := make([]queuedCLITurn, 0, len(a.inbox))
	for _, item := range a.inbox {
		if cliSubscriberMatches(sid, item.turn.SessionID) {
			backlog = append(backlog, item.turn)
		} else {
			kept = append(kept, item)
		}
	}
	a.inbox = kept
	l := &cliListener{sessionID: sid, seq: a.nextSubscriberSeqLocked(), ch: make(chan CLIVoiceTurn, cliListenBuffer)}
	a.listeners = append(a.listeners, l)
	a.mu.Unlock()

	var undelivered []CLIVoiceTurn
	defer func() { a.removeListener(l, undelivered) }()

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{}) // The stream is long-lived by design.
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	send := func(turn CLIVoiceTurn) error {
		if err := enc.Encode(turn); err != nil {
			return err
		}
		return rc.Flush()
	}
	for i, turn := range backlog {
		if send(turn) != nil {
			undelivered = append(undelivered, backlog[i:]...)
			return
		}
	}
	if rc.Flush() != nil {
		return
	}

	keepalive := time.NewTicker(cliListenKeepalive)
	defer keepalive.Stop()
	for {
		select {
		case turn := <-l.ch:
			if send(turn) != nil {
				undelivered = append(undelivered, turn)
				return
			}
		case <-keepalive.C:
			if _, err := io.WriteString(w, "\n"); err != nil || rc.Flush() != nil {
				return
			}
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
	mu    sync.Mutex
}

func (w *idleWatchReader) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	if n > 0 {
		w.mu.Lock()
		w.timer.Reset(w.idle)
		w.mu.Unlock()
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
	watch.mu.Lock()
	watch.timer = time.AfterFunc(cliListenIdleTimeout, cancel)
	watch.mu.Unlock()
	defer watch.timer.Stop()

	dec := json.NewDecoder(watch)
	for {
		var turn CLIVoiceTurn
		if err := dec.Decode(&turn); err != nil {
			return true, err
		}
		if turn.Outcome == "" {
			continue
		}
		if err := onTurn(turn); err != nil {
			return true, listenCallbackError{err}
		}
	}
}
