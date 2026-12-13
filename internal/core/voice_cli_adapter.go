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
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	voiceBridgeIPCFileName = "voice-bridge.ipc.json"
	cliInboxTTL            = 2 * time.Minute
	cliActiveTurnTTL       = 10 * time.Minute
)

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
	expiresAt time.Time
}

type activeCLITurn struct {
	sessionID string
	emit      VoiceTurnEventSink
	expiresAt time.Time
}

type cliWaiter struct {
	sessionID string
	seq       uint64
	ch        chan CLIVoiceTurn
}

// CLIVoiceAdapter is the universal fallback VoiceRuntimeAdapter inside the background bridge daemon
// for unknown / standalone CLI agent environments using SKILL.md (`nearic voice wait` + `nearic voice reply`).
type CLIVoiceAdapter struct {
	ipcPath string
	token   string
	ln      net.Listener
	srv     *http.Server

	mu          sync.Mutex
	closed      bool
	inbox       []queuedCLITurn
	waiters     []*cliWaiter
	listeners   []*cliListener // `nearic voice listen` streams, see voice_listen.go.
	subSeq      uint64
	done        chan struct{}
	activeTurns map[string]activeCLITurn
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

// NewCLIVoiceAdapter starts an authenticated loopback-only HTTP IPC server for `nearic voice wait` / `reply`.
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
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/wait", a.handleWait)
	mux.HandleFunc("/listen", a.handleListen)
	mux.HandleFunc("/reply", a.handleReply)
	mux.HandleFunc("/progress", a.handleProgress)
	// No WriteTimeout: `/wait` and the `/listen` NDJSON stream are long-lived responses.
	a.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	if err := os.MkdirAll(filepath.Dir(ipcPath), 0700); err != nil {
		_ = ln.Close()
		return nil, err
	}
	infoBytes, err := json.Marshal(voiceBridgeIPCInfo{
		Addr:  ln.Addr().String(),
		Token: token,
		PID:   os.Getpid(),
	})
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	tmpPath := ipcPath + ".tmp"
	if err := os.WriteFile(tmpPath, append(infoBytes, '\n'), 0600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	if err := os.Rename(tmpPath, ipcPath); err != nil {
		_ = os.Remove(tmpPath)
		_ = ln.Close()
		return nil, err
	}

	go func() {
		_ = a.srv.Serve(ln)
	}()
	return a, nil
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

func (a *CLIVoiceAdapter) pruneLocked(now time.Time) {
	kept := a.inbox[:0]
	for _, item := range a.inbox {
		if now.Before(item.expiresAt) {
			kept = append(kept, item)
		}
	}
	a.inbox = kept
	for id, active := range a.activeTurns {
		if now.After(active.expiresAt) {
			delete(a.activeTurns, id)
		}
	}
}

func (a *CLIVoiceAdapter) DeliverTurn(
	_ context.Context,
	session BindingTarget,
	turn InboundVoiceTurn,
	emit VoiceTurnEventSink,
) (VoiceDeliveryStatus, error) {
	now := time.Now().UTC()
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
		ReceivedAt:              now.Format(time.RFC3339),
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return DeliveryRuntimeOffline, errors.New("cli voice adapter closed")
	}
	a.pruneLocked(now)
	a.activeTurns[turn.TurnID] = activeCLITurn{
		sessionID: sid,
		emit:      emit,
		expiresAt: now.Add(cliActiveTurnTTL),
	}

	// Deliver immediately and exactly once to the longest-waiting matching `nearic voice wait`
	// or `nearic voice listen` subscriber.
	if a.dispatchLocked(cliTurn) {
		return DeliveryStartedIdle, nil
	}

	a.inbox = append(a.inbox, queuedCLITurn{
		turn:      cliTurn,
		expiresAt: now.Add(cliInboxTTL),
	})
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
		TimeoutMs int    `json:"timeoutMs"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
	sid := strings.ToLower(strings.TrimSpace(req.SessionID))
	timeout := 120 * time.Second
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		if timeout > 10*time.Minute {
			timeout = 10 * time.Minute
		}
	}

	a.mu.Lock()
	a.pruneLocked(time.Now().UTC())
	for i, item := range a.inbox {
		if sid == "" || strings.EqualFold(item.turn.SessionID, sid) {
			found := item.turn
			a.inbox = append(a.inbox[:i], a.inbox[i+1:]...)
			a.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(found)
			return
		}
	}
	waiter := &cliWaiter{
		sessionID: sid,
		seq:       a.nextSubscriberSeqLocked(),
		ch:        make(chan CLIVoiceTurn, 1),
	}
	a.waiters = append(a.waiters, waiter)
	a.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case turn := <-waiter.ch:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(turn)
	case <-timer.C:
		a.removeWaiter(waiter)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(CLIVoiceTurn{Outcome: "timeout"})
	case <-r.Context().Done():
		a.removeWaiter(waiter)
	case <-a.done:
		a.removeWaiter(waiter)
	}
}

func (a *CLIVoiceAdapter) removeWaiter(target *cliWaiter) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, w := range a.waiters {
		if w == target {
			a.waiters = append(a.waiters[:i], a.waiters[i+1:]...)
			return
		}
	}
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
		TurnID string `json:"turnId"`
		Text   string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024*1024)).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	turnID := strings.TrimSpace(req.TurnID)
	text := strings.TrimSpace(req.Text)
	if turnID == "" || text == "" {
		http.Error(w, "turnId and text are required", http.StatusBadRequest)
		return
	}

	a.mu.Lock()
	a.pruneLocked(time.Now().UTC())
	active, ok := a.activeTurns[turnID]
	if ok && kind == EventTurnCompleted {
		delete(a.activeTurns, turnID)
	}
	a.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if !ok || active.emit == nil {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"outcome": "turn_not_found",
			"turnId":  turnID,
		})
		return
	}
	active.emit(kind, text)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"outcome": outcome,
		"turnId":  turnID,
	})
}

func (a *CLIVoiceAdapter) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	close(a.done) // Ends `/wait` and `/listen` streams so Shutdown does not wait for them.
	a.mu.Unlock()

	if a.ipcPath != "" {
		raw, err := os.ReadFile(a.ipcPath)
		if err == nil {
			var info voiceBridgeIPCInfo
			if json.Unmarshal(raw, &info) == nil && info.PID == os.Getpid() {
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
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	body, _ := json.Marshal(map[string]any{
		"sessionId": sessionID,
		"timeoutMs": int(timeout / time.Millisecond),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+info.Addr+"/wait", bytes.NewReader(body))
	if err != nil {
		return CLIVoiceTurn{}, err
	}
	req.Header.Set("Authorization", "Bearer "+info.Token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: timeout + 5*time.Second}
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

// ReplyVoiceTurnCLI sends the agent's final reply for turnID back through the local bridge daemon to BOX.
func ReplyVoiceTurnCLI(ctx context.Context, turnID, text string) (map[string]any, error) {
	ipcPath, err := voiceBridgeIPCPath()
	if err != nil {
		return nil, err
	}
	return sendVoiceOutboundAt(ctx, ipcPath, "/reply", turnID, text)
}

func sendVoiceOutboundAt(ctx context.Context, ipcPath, endpoint, turnID, text string) (map[string]any, error) {
	info, err := readVoiceBridgeIPC(ipcPath)
	if err != nil {
		return nil, errors.New("voice bridge daemon is not running")
	}
	body, _ := json.Marshal(map[string]any{
		"turnId": turnID,
		"text":   text,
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
		return nil, fmt.Errorf("voice reply failed with HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound {
		return out, errors.New("active voice turn not found or expired")
	}
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("voice reply failed with HTTP %d", resp.StatusCode)
	}
	return out, nil
}
