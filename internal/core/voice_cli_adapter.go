package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	voiceBridgeIPCFileName = "voice-bridge.ipc.json"
	cliInboxTTL            = 2 * time.Minute
	cliActiveTurnTTL       = 10 * time.Minute
	// A standalone agent answers with `voice reply` and then starts the next
	// `voice wait`. A turn spoken in that gap, or right after a timed-out wait,
	// is queued for a session whose listener left recently. Sessions that never
	// had a listener, or lost it long ago, still get cli_no_waiter at once.
	cliListenerGrace = 15 * time.Second
	cliGraceInboxTTL = 2 * cliListenerGrace
)

var errCLINoWaiter = errors.New("no CLI listener for this session")

type voiceBridgeIPCInfo struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

// CLIVoiceTurn represents an inbound spoken utterance from BOX delivered through the local daemon IPC.
type CLIVoiceTurn struct {
	Outcome                 string `json:"outcome"`
	TurnID                  string `json:"turnId,omitempty"`
	SessionID               string `json:"sessionId,omitempty"`
	Transcript              string `json:"transcript,omitempty"`
	InterruptedSpokenPrefix string `json:"interruptedSpokenPrefix,omitempty"`
	InterruptedPlayedMs     int    `json:"interruptedPlayedMs,omitempty"`
	InterruptedTruncated    bool   `json:"interruptedTruncated,omitempty"`
	ReceivedAt              string `json:"receivedAt,omitempty"`
}

type queuedCLITurn struct {
	turn      CLIVoiceTurn
	emit      VoiceTurnEventSink
	expiresAt time.Time
}

type activeCLITurn struct {
	detached  bool // explicit replies only after the binding changes
	sessionID string
	emit      VoiceTurnEventSink
	sequence  uint64
	expiresAt time.Time
}

type cliWaiter struct {
	sessionID string
	seq       uint64
	ctx       context.Context
	ch        chan CLIVoiceTurn
}

type observedCLISession struct {
	target         BindingTarget
	keyboardTurnID string
}

// CLIVoiceAdapter is the universal fallback VoiceRuntimeAdapter inside the background bridge daemon
// for unknown / standalone CLI agent environments using SKILL.md (`voice wait`, `voice listen`, `wrap`, `voice progress` and `voice reply`).
type CLIVoiceAdapter struct {
	ipcPath string
	token   string
	ln      net.Listener
	srv     *http.Server

	mu          sync.Mutex
	closed      bool
	published   bool
	inbox       []queuedCLITurn
	waiters     []*cliWaiter
	listeners   []*cliListener
	subSeq      uint64
	done        chan struct{}
	activeTurns map[string]activeCLITurn
	sequence    uint64
	observed    map[string]observedCLISession
	passiveSink PassiveTurnEventSink
	// recentUntil marks sessions whose listener detached or whose voice turn
	// was answered within cliListenerGrace.
	recentUntil map[string]time.Time
}

func voiceBridgeIPCPath() (string, error) {
	dir, err := privateRouteDirectory()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, voiceBridgeIPCFileName), nil
}

// ClearVoiceBridgeIPC removes the local loopback IPC descriptor if owned by the current process or stale.
func ClearVoiceBridgeIPC() {
	path, err := voiceBridgeIPCPath()
	if err != nil {
		return
	}
	_ = os.Remove(path)
}

// NewCLIVoiceAdapter starts an authenticated loopback-only HTTP server.
// Only the daemon holding the profile lock publishes it, on its first binding sync.
// This keeps --check and competing startups from taking over the IPC descriptor.
func NewCLIVoiceAdapter() (*CLIVoiceAdapter, error) {
	path, err := voiceBridgeIPCPath()
	if err != nil {
		return nil, err
	}
	return newCLIVoiceAdapterAt(path)
}

func newCLIVoiceAdapterAt(ipcPath string) (*CLIVoiceAdapter, error) {
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(tokenBytes)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}

	a := &CLIVoiceAdapter{
		ipcPath:     ipcPath,
		token:       token,
		ln:          ln,
		done:        make(chan struct{}),
		activeTurns: make(map[string]activeCLITurn),
		recentUntil: make(map[string]time.Time),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/wait", a.handleWait)
	mux.HandleFunc("/listen", a.handleListen)
	mux.HandleFunc("/reply", a.handleReply)
	mux.HandleFunc("/progress", a.handleProgress)
	a.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		_ = a.srv.Serve(ln)
	}()
	return a, nil
}

func (a *CLIVoiceAdapter) publishIPC() error {
	if err := os.MkdirAll(filepath.Dir(a.ipcPath), 0700); err != nil {
		return err
	}
	infoBytes, err := json.Marshal(voiceBridgeIPCInfo{
		Addr:  a.ln.Addr().String(),
		Token: a.token,
		PID:   os.Getpid(),
	})
	if err != nil {
		return err
	}
	tmpPath := a.ipcPath + ".tmp"
	if err := os.WriteFile(tmpPath, append(infoBytes, '\n'), 0600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, a.ipcPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}

	return nil
}

func (a *CLIVoiceAdapter) AdapterKind() AdapterKind {
	return AdapterAuto
}

func (a *CLIVoiceAdapter) Capabilities() []string {
	return []string{"live_deltas", "inter_tick_progress"}
}

func (a *CLIVoiceAdapter) Prewarm(_ context.Context, _ BindingTarget) error {
	return nil
}

func (a *CLIVoiceAdapter) SyncObservedBindings(ctx context.Context, bindings []BindingTarget, sink PassiveTurnEventSink) {
	var failed []queuedCLITurn
	a.mu.Lock()
	next := make(map[string]observedCLISession, len(bindings))
	for _, target := range bindings {
		sid := strings.ToLower(strings.TrimSpace(target.SessionID))
		session := a.observed[sid]
		if session.target != target {
			session = observedCLISession{target: target}
		}
		next[sid] = session
	}
	// A real detach ends subscriptions. On daemon shutdown the child streams
	// reconnect to the replacement daemon instead.
	if ctx.Err() == nil {
		for sid, old := range a.observed {
			if fresh, ok := next[sid]; !ok || fresh.target != old.target {
				failed = append(failed, a.disconnectSubscribersLocked(sid)...)
			}
		}
	}
	a.observed, a.passiveSink = next, sink
	if !a.published && !a.closed {
		a.published = a.publishIPC() == nil
	}
	a.mu.Unlock()
	failCLITurns(failed)
}

// Expired queued turns are removed only by expireInbox, which reports them
// as failed after the queued ACK. Other paths just skip them.
func (a *CLIVoiceAdapter) pruneLocked(now time.Time) {
	for id, active := range a.activeTurns {
		if !now.Before(active.expiresAt) {
			delete(a.activeTurns, id)
		}
	}
	for sid, until := range a.recentUntil {
		if !now.Before(until) {
			delete(a.recentUntil, sid)
		}
	}
}

func (a *CLIVoiceAdapter) markRecentLocked(sid string, now time.Time) {
	if sid != "" {
		a.recentUntil[sid] = now.Add(cliListenerGrace)
	}
}

// expireInbox drops queued turns nobody claimed in time and emits turn_failed
// outside the lock, so the service does not keep waiting on a queued ACK.
func (a *CLIVoiceAdapter) expireInbox() {
	now := time.Now()
	var expired []queuedCLITurn
	a.mu.Lock()
	kept := a.inbox[:0]
	for _, item := range a.inbox {
		if now.Before(item.expiresAt) {
			kept = append(kept, item)
		} else {
			expired = append(expired, item)
		}
	}
	clear(a.inbox[len(kept):])
	a.inbox = kept
	closed := a.closed
	a.mu.Unlock()
	if closed {
		return
	}
	failCLITurns(expired)
}

func failCLITurns(items []queuedCLITurn) {
	for _, item := range items {
		if item.emit != nil {
			item.emit(EventTurnFailed, "")
		}
	}
}

// Only turns handed to a listener can receive an implicit reply. An unread
// queued turn must never take the current turn's place.
func (a *CLIVoiceAdapter) activateLocked(turn CLIVoiceTurn, emit VoiceTurnEventSink, now time.Time) {
	a.sequence++
	a.activeTurns[turn.TurnID] = activeCLITurn{
		sessionID: turn.SessionID, emit: emit, sequence: a.sequence, expiresAt: now.Add(cliActiveTurnTTL),
	}
}

func (a *CLIVoiceAdapter) latestTurnLocked(sid string) string {
	var id string
	var latest uint64
	for tid, active := range a.activeTurns {
		if !active.detached && active.sessionID == sid && active.sequence > latest {
			id, latest = tid, active.sequence
		}
	}
	return id
}

func (a *CLIVoiceAdapter) DeliverTurn(
	_ context.Context,
	session BindingTarget,
	turn InboundVoiceTurn,
	emit VoiceTurnEventSink,
) (VoiceDeliveryStatus, error) {
	now := time.Now()
	sid := strings.ToLower(strings.TrimSpace(session.SessionID))
	if sid == "" {
		sid = strings.ToLower(strings.TrimSpace(turn.TargetSessionID))
	}
	cliTurn := CLIVoiceTurn{
		Outcome:                 "voice_turn",
		TurnID:                  turn.TurnID,
		SessionID:               sid,
		Transcript:              strings.TrimSpace(turn.Transcript),
		InterruptedSpokenPrefix: turn.InterruptedSpokenPrefix,
		InterruptedPlayedMs:     turn.InterruptedPlayedMs,
		InterruptedTruncated:    turn.InterruptedTruncated,
		ReceivedAt:              now.UTC().Format(time.RFC3339),
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return DeliveryRuntimeOffline, errors.New("cli voice adapter closed")
	}
	a.pruneLocked(now)
	item := queuedCLITurn{turn: cliTurn, emit: emit}
	if len(a.inbox) > 0 && a.hasActiveSubscriberLocked(sid) {
		a.drainInboxLocked(sid, now)
	}
	if a.dispatchLocked(item, now) {
		return DeliveryStartedIdle, nil
	}
	ttl := cliInboxTTL
	if !a.hasActiveSubscriberLocked(sid) && a.latestTurnLocked(sid) == "" {
		if until, ok := a.recentUntil[sid]; !ok || !now.Before(until) {
			return DeliveryRuntimeOffline, errCLINoWaiter
		}
		ttl = cliGraceInboxTTL
	}
	item.expiresAt = now.Add(ttl)
	a.inbox = append(a.inbox, item)
	// Fire just after the deadline so expireInbox sees the item as expired.
	time.AfterFunc(ttl+10*time.Millisecond, a.expireInbox)
	return DeliveryQueued, nil
}

func (a *CLIVoiceAdapter) authorize(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return len(auth) == len(a.token) && subtle.ConstantTimeCompare([]byte(auth), []byte(a.token)) == 1
}

func (a *CLIVoiceAdapter) handleWait(w http.ResponseWriter, r *http.Request) {
	if !a.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		SessionID string `json:"sessionId"`
		TimeoutMs int64  `json:"timeoutMs"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil ||
		strings.TrimSpace(req.SessionID) == "" || req.TimeoutMs > math.MaxInt64/int64(time.Millisecond) {
		http.Error(w, "invalid wait request", http.StatusBadRequest)
		return
	}
	sid := strings.ToLower(strings.TrimSpace(req.SessionID))
	turn := a.wait(r.Context(), sid, req.TimeoutMs)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(turn)
}

func (a *CLIVoiceAdapter) wait(ctx context.Context, sid string, timeoutMs int64) CLIVoiceTurn {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return CLIVoiceTurn{Outcome: "bridge_stopped"}
	}
	now := time.Now()
	a.pruneLocked(now)
	for i, item := range a.inbox {
		if item.turn.SessionID == sid && now.Before(item.expiresAt) {
			a.inbox = slices.Delete(a.inbox, i, i+1)
			a.activateLocked(item.turn, item.emit, now)
			a.mu.Unlock()
			return item.turn
		}
	}
	waiter := &cliWaiter{sessionID: sid, seq: a.nextSubscriberSeqLocked(), ctx: ctx, ch: make(chan CLIVoiceTurn, 1)}
	a.waiters = append(a.waiters, waiter)
	a.mu.Unlock()

	var deadline <-chan time.Time
	if timeoutMs > 0 {
		timer := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
		defer timer.Stop()
		deadline = timer.C
	}
	select {
	case turn := <-waiter.ch:
		return turn
	case <-deadline:
	case <-ctx.Done():
	}

	// Delivery, shutdown and expiry compete for the same waiter under mu.
	// If another path claimed it first, return its already buffered result.
	a.mu.Lock()
	defer a.mu.Unlock()
	if i := slices.Index(a.waiters, waiter); i >= 0 {
		a.waiters = slices.Delete(a.waiters, i, i+1)
		// The agent usually re-arms right after a timeout; keep its next turn.
		a.markRecentLocked(sid, time.Now())
		return CLIVoiceTurn{Outcome: "timeout"}
	}
	return <-waiter.ch
}

func (a *CLIVoiceAdapter) handleReply(w http.ResponseWriter, r *http.Request) {
	a.handleOutbound(w, r, EventTurnCompleted, "replied")
}

func (a *CLIVoiceAdapter) handleProgress(w http.ResponseWriter, r *http.Request) {
	a.handleOutbound(w, r, EventInterTickProgress, "progress_sent")
}

func (a *CLIVoiceAdapter) handleOutbound(w http.ResponseWriter, r *http.Request, kind OutboundEventKind, outcome string) {
	if !a.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		TurnID    string `json:"turnId"`
		SessionID string `json:"sessionId"`
		Text      string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024*1024)).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	turnID := strings.ToLower(strings.TrimSpace(req.TurnID))
	sid := strings.ToLower(strings.TrimSpace(req.SessionID))
	text := strings.TrimSpace(req.Text)
	if (turnID == "" && sid == "") || text == "" {
		http.Error(w, "turnId or sessionId and text are required", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	id, emit := a.resolveOutbound(turnID, sid, kind)
	if emit == nil {
		w.WriteHeader(http.StatusNotFound)
		outcome = "turn_not_found"
		if turnID == "" {
			outcome = "session_not_found"
		}
	} else {
		emit(kind, text)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"outcome": outcome, "turnId": id})
}

// Resolve and claim the turn under the lock, then invoke the bridge outside it.
func (a *CLIVoiceAdapter) resolveOutbound(turnID, sid string, kind OutboundEventKind) (string, VoiceTurnEventSink) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneLocked(time.Now())
	if turnID == "" {
		turnID = a.latestTurnLocked(sid)
	}
	if turnID != "" {
		active, ok := a.activeTurns[turnID]
		if !ok || (sid != "" && active.sessionID != sid) {
			return turnID, nil
		}
		if kind == EventTurnCompleted {
			delete(a.activeTurns, turnID)
			// The next `voice wait` is about to start; do not reject a quick follow-up.
			if !active.detached {
				a.markRecentLocked(active.sessionID, time.Now())
			}
		}
		return turnID, active.emit
	}

	session, ok := a.observed[sid]
	sink := a.passiveSink
	if !ok || sink == nil || a.closed {
		return "", nil
	}
	// Keyboard progress and completion share one ID until the final reply.
	if session.keyboardTurnID == "" {
		session.keyboardTurnID = NewOperationID()
	}
	turnID = session.keyboardTurnID
	if kind == EventTurnCompleted {
		session.keyboardTurnID = ""
	}
	a.observed[sid] = session
	return turnID, func(kind OutboundEventKind, text string) {
		sink(PassiveKeyboardEvent{SessionID: sid, TurnID: turnID, Kind: kind, Text: text})
	}
}

func (a *CLIVoiceAdapter) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	close(a.done)
	// Release every blocked /wait handler before Shutdown, which waits for
	// active handlers and does not cancel their request contexts.
	for _, waiter := range a.waiters {
		waiter.ch <- CLIVoiceTurn{Outcome: "bridge_stopped"}
	}
	a.waiters = nil
	a.inbox = nil
	a.mu.Unlock()

	if a.ipcPath != "" {
		raw, err := os.ReadFile(a.ipcPath)
		if err == nil {
			var info voiceBridgeIPCInfo
			if json.Unmarshal(raw, &info) == nil && info.PID == os.Getpid() && info.Token == a.token {
				_ = os.Remove(a.ipcPath)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return a.srv.Shutdown(ctx)
}

func readVoiceBridgeIPC(ipcPath string) (voiceBridgeIPCInfo, error) {
	raw, err := os.ReadFile(ipcPath)
	if err != nil {
		return voiceBridgeIPCInfo{}, err
	}
	var info voiceBridgeIPCInfo
	if err := json.Unmarshal(raw, &info); err != nil || info.Addr == "" || info.Token == "" {
		return voiceBridgeIPCInfo{}, errors.New("invalid voice-bridge IPC descriptor")
	}
	return info, nil
}

func waitForVoiceBridgeIPC(ctx context.Context, ipcPath string, autoStart bool) (voiceBridgeIPCInfo, error) {
	if info, err := readVoiceBridgeIPC(ipcPath); err == nil {
		if conn, derr := net.DialTimeout("tcp", info.Addr, 300*time.Millisecond); derr == nil {
			_ = conn.Close()
			return info, nil
		}
	}
	if autoStart {
		_ = StartVoiceBridgeBackground("")
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return voiceBridgeIPCInfo{}, ctx.Err()
		}
		if info, err := readVoiceBridgeIPC(ipcPath); err == nil {
			if conn, derr := net.DialTimeout("tcp", info.Addr, 300*time.Millisecond); derr == nil {
				_ = conn.Close()
				return info, nil
			}
		}
		select {
		case <-ctx.Done():
			return voiceBridgeIPCInfo{}, ctx.Err()
		case <-time.After(80 * time.Millisecond):
		}
	}
	return voiceBridgeIPCInfo{}, errors.New("voice bridge daemon is not running (run nearic connect first)")
}

// WaitVoiceTurnCLI ensures the background voice bridge is running and waits for the next spoken turn from BOX.
func WaitVoiceTurnCLI(ctx context.Context, sessionID string, timeout time.Duration) (CLIVoiceTurn, error) {
	ipcPath, err := voiceBridgeIPCPath()
	if err != nil {
		return CLIVoiceTurn{}, err
	}
	return waitVoiceTurnAt(ctx, ipcPath, sessionID, timeout, true)
}

func waitVoiceTurnAt(ctx context.Context, ipcPath, sessionID string, timeout time.Duration, autoStart bool) (CLIVoiceTurn, error) {
	info, err := waitForVoiceBridgeIPC(ctx, ipcPath, autoStart)
	if err != nil {
		return CLIVoiceTurn{}, err
	}
	client := &http.Client{}
	if timeout > 0 {
		if timeout < time.Millisecond {
			timeout = time.Millisecond
		}
		if timeout <= math.MaxInt64-5*time.Second {
			client.Timeout = timeout + 5*time.Second
		}
	}
	body, _ := json.Marshal(map[string]any{
		"sessionId": sessionID,
		"timeoutMs": timeout.Milliseconds(),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+info.Addr+"/wait", bytes.NewReader(body))
	if err != nil {
		return CLIVoiceTurn{}, err
	}
	req.Header.Set("Authorization", "Bearer "+info.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return CLIVoiceTurn{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return CLIVoiceTurn{}, fmt.Errorf("voice wait failed with HTTP %d", resp.StatusCode)
	}
	var turn CLIVoiceTurn
	if err := json.NewDecoder(resp.Body).Decode(&turn); err != nil {
		return CLIVoiceTurn{}, err
	}
	return turn, nil
}

// ReplyVoiceTurnCLI sends a final voice or keyboard reply through the local bridge.
func ReplyVoiceTurnCLI(ctx context.Context, turnID, sessionID, text string) (map[string]any, error) {
	return sendVoiceOutbound(ctx, "/reply", turnID, sessionID, text)
}

// ProgressVoiceTurnCLI reports progress without closing the current turn.
func ProgressVoiceTurnCLI(ctx context.Context, turnID, sessionID, text string) (map[string]any, error) {
	return sendVoiceOutbound(ctx, "/progress", turnID, sessionID, text)
}

func sendVoiceOutbound(ctx context.Context, endpoint, turnID, sessionID, text string) (map[string]any, error) {
	ipcPath, err := voiceBridgeIPCPath()
	if err != nil {
		return nil, err
	}
	return sendVoiceOutboundAt(ctx, ipcPath, endpoint, turnID, sessionID, text)
}

func sendVoiceOutboundAt(ctx context.Context, ipcPath, endpoint, turnID, sessionID, text string) (map[string]any, error) {
	info, err := waitForVoiceBridgeIPC(ctx, ipcPath, true)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]any{
		"turnId":    turnID,
		"sessionId": sessionID,
		"text":      text,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+info.Addr+endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+info.Token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("voice command failed with HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound {
		if out["outcome"] == "session_not_found" {
			return out, errors.New("bound CLI session not found")
		}
		return out, errors.New("active voice turn not found or expired")
	}
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("voice command failed with HTTP %d", resp.StatusCode)
	}
	return out, nil
}
