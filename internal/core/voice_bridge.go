package core

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	ConnectorVoiceWSPath        = "/connector/v1/voice/bridge"
	wsMagicGUID                 = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	DefaultPendingCompletionTTL = 30_000
	wsHandshakeTimeout          = 15 * time.Second
	wsReadIdleTimeout           = 45 * time.Second
	wsKeepalivePingInterval     = 20 * time.Second
	defaultArchiveCheckInterval = 5 * time.Second
	wsMaxMessageBytes           = 8 * 1024 * 1024
)

var (
	ErrVoiceAuthRevoked     = errors.New("voice bridge access revoked")
	ErrVoiceAuthRequired    = errors.New("voice bridge sign-in required")
	ErrVoiceNoBoundSessions = errors.New("voice bridge has no bound sessions")
)

type VoiceBridgeAuth struct {
	BearerToken string
	PrivateKey  ed25519.PrivateKey
	KeyID       string
}

type VoiceBridgeOptions struct {
	Endpoint                string
	TLSConfig               *tls.Config
	AuthProvider            func(ctx context.Context) (VoiceBridgeAuth, error)
	RefreshAuthProvider     func(ctx context.Context) (VoiceBridgeAuth, error)
	ReloadLocalSessions     func(ctx context.Context) ([]BridgeSessionBinding, error)
	ReloadLocalSnapshot      func(ctx context.Context) (VoiceBridgeStateSnapshot, error)
	DiscoverAccountSessions  func(accountSessions []AccountSessionHint) []BridgeSessionBinding
	DiscoverArchivedSessions func(accountSessions []AccountSessionHint) []BridgeSessionBinding
	CheckLocalArchived       func() map[string]bool
	ArchiveCheckInterval     time.Duration
	Adapter                  VoiceRuntimeAdapter
	InitialSessions         []BridgeSessionBinding
	InitialUnresolvedRoutes []UnresolvedVoiceRoute
	PendingCompletionTtlMs  int
	ReconnectMinDelay       time.Duration
	ReconnectMaxDelay       time.Duration
	UnresolvedRetryDelay    time.Duration
	ExitWhenZeroSessions    bool
	OnZeroSessions          func()
	OnStateChange           func(BridgeConnectionState)
}

type bufferedCompletion struct {
	payload   []byte
	expiresAt time.Time
	binding   BridgeSessionBinding
}

// ConnectorVoiceBridge maintains the persistent duplex WebSocket link to Nearic Service.
type ConnectorVoiceBridge struct {
	opts                VoiceBridgeOptions
	logPath             string
	ttlMs               int
	mu                  sync.Mutex
	state               BridgeConnectionState
	bindings            map[string]BridgeSessionBinding
	discoveredBindings  map[string]BridgeSessionBinding
	unresolvedRoutes    []UnresolvedVoiceRoute
	unresolvedRetryWake chan struct{}
	sawActiveFilter     bool
	routes              map[string]AccountSessionHint
	accountSessions     []AccountSessionHint
	reportedArchived    map[string]archivedReportKey
	addressedTurns      map[string]addressedOutcome
	addressedOrder      []string
	inFlightCount       map[string]int
	inFlightBindings    map[string]BridgeSessionBinding
	activeWs            *wsClientConn
	seqByTurn           map[string]int
	pending             []bufferedCompletion
	shouldAutoExit      bool
	runCtx              context.Context
	// instanceID identifies this process across its reconnects. The service
	// offers a reserved answer again only to the instance that remembers it.
	instanceID string
}

// addressedOutcome remembers an addressed attempt so a repeated frame is
// never a second user turn. A known result is reported again for that turn.
type addressedOutcome struct {
	turnID string
	status VoiceDeliveryStatus
}

type archivedReportKey struct {
	generation int64
	sourceKey  string
	contextKey string
}

func newBridgeInstanceID() string {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return ""
	}
	random[6] = (random[6] & 0x0f) | 0x40
	random[8] = (random[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", random[:4], random[4:6], random[6:8], random[8:10], random[10:])
}

func NewConnectorVoiceBridge(opts VoiceBridgeOptions) (*ConnectorVoiceBridge, error) {
	if opts.Adapter == nil || !ValidAdapterKind(opts.Adapter.AdapterKind()) {
		return nil, errors.New("invalid ConnectorVoiceBridge.adapterKind")
	}
	if opts.AuthProvider == nil {
		return nil, errors.New("VoiceBridgeOptions.AuthProvider is required")
	}
	ttl := opts.PendingCompletionTtlMs
	if ttl == 0 {
		ttl = DefaultPendingCompletionTTL
	}
	if ttl < 5000 || ttl > 60000 {
		return nil, errors.New("ConnectorVoiceBridge.pendingCompletionTtlMs must be in 5000..60000")
	}
	if opts.ReconnectMinDelay <= 0 {
		opts.ReconnectMinDelay = 120 * time.Millisecond
	}
	if opts.ReconnectMaxDelay <= 0 {
		opts.ReconnectMaxDelay = 3 * time.Second
	}
	if opts.UnresolvedRetryDelay <= 0 {
		opts.UnresolvedRetryDelay = 2 * time.Second
	}
	b := &ConnectorVoiceBridge{
		opts:                opts,
		logPath:             voiceBridgeLogPath(),
		ttlMs:               ttl,
		state:               BridgeDisconnected,
		bindings:            make(map[string]BridgeSessionBinding),
		discoveredBindings:  make(map[string]BridgeSessionBinding),
		unresolvedRetryWake: make(chan struct{}, 1),
		inFlightCount:       make(map[string]int),
		inFlightBindings:    make(map[string]BridgeSessionBinding),
		seqByTurn:           make(map[string]int),
		reportedArchived:    make(map[string]archivedReportKey),
		addressedTurns:      make(map[string]addressedOutcome),
		instanceID:          newBridgeInstanceID(),
	}
	if err := b.MergeBindingsSnapshot(opts.InitialSessions, opts.InitialUnresolvedRoutes); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *ConnectorVoiceBridge) ConnectionState() BridgeConnectionState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func (b *ConnectorVoiceBridge) setState(next BridgeConnectionState) {
	b.mu.Lock()
	changed := b.state != next
	b.state = next
	cb := b.opts.OnStateChange
	b.mu.Unlock()
	if changed && cb != nil {
		cb(next)
	}
}

func (b *ConnectorVoiceBridge) normalizeBinding(item BridgeSessionBinding) (BridgeSessionBinding, error) {
	wakeCapableSurface := IsSurfaceVoiceWakeCapable(b.opts.Adapter.AdapterKind())
	caps := b.opts.Adapter.Capabilities()
	item.SessionID = strings.ToLower(strings.TrimSpace(item.SessionID))
	if !wakeCapableSurface {
		item.VoiceWakeCapable = false
	}
	platform := normalizePlatformKey(item.Platform)
	if platform == "" {
		platform = normalizePlatformKey(string(b.opts.Adapter.AdapterKind()))
	}
	item.Application = ""
	switch platform {
	case "codex":
		item.Application = "Codex"
	case "claude":
		item.Application = "Claude Code"
	case "openclaw":
		item.Application = "OpenClaw"
	}
	item.CanSend = item.VoiceWakeCapable && item.ConversationID != "" && (platform == "codex" || platform == "claude")
	if len(item.Capabilities) == 0 && len(caps) > 0 {
		item.Capabilities = append([]string(nil), caps...)
	}
	if item.CanSend && !slices.Contains(item.Capabilities, "question_answers_v1") {
		item.Capabilities = append(slices.Clone(item.Capabilities), "question_answers_v1")
	}
	if err := item.Validate(); err != nil {
		return BridgeSessionBinding{}, err
	}
	return item, nil
}

// Active routes exclude callbacks and queued events from retired bindings.
// A local alias survives a transfer, so compare both opaque keys, not only the UUID.
func (b *ConnectorVoiceBridge) liveBindingLocked(sid string) (BridgeSessionBinding, bool) {
	item, ok := b.bindings[sid]
	if !ok {
		item, ok = b.discoveredBindings[sid]
	}
	if hint, known := b.routes[sid]; known {
		if hint.SourceKey != "" && hint.SourceKey != item.SourceKey || hint.ContextKey != "" && hint.ContextKey != item.ContextKey {
			return BridgeSessionBinding{}, false
		}
		item.Generation = hint.Generation
	}
	return item, ok
}

func (b *ConnectorVoiceBridge) effectiveBindingsLocked(now time.Time) map[string]BridgeSessionBinding {
	merged := make(map[string]BridgeSessionBinding, len(b.bindings)+len(b.discoveredBindings)+len(b.inFlightBindings))
	for _, item := range b.pending {
		if now.Before(item.expiresAt) && item.binding.SessionID != "" {
			merged[item.binding.SessionID] = item.binding
		}
	}
	for k, v := range b.inFlightBindings {
		merged[k] = v
	}
	for k, v := range b.discoveredBindings {
		merged[k] = v
	}
	for k, v := range b.bindings {
		merged[k] = v
	}
	return merged
}

func (b *ConnectorVoiceBridge) canAutoExitZeroLocked() bool {
	return len(b.bindings)+len(b.discoveredBindings) == 0 && len(b.unresolvedRoutes) == 0
}

func (b *ConnectorVoiceBridge) signalUnresolvedRetry() {
	select {
	case b.unresolvedRetryWake <- struct{}{}:
	default:
	}
}

func (b *ConnectorVoiceBridge) mergeBindingsSnapshot(
	sessions []BridgeSessionBinding,
	unresolved []UnresolvedVoiceRoute,
) (bool, error) {
	next := make(map[string]BridgeSessionBinding, len(sessions))
	for _, raw := range sessions {
		item, err := b.normalizeBinding(raw)
		if err != nil {
			return false, err
		}
		next[item.SessionID] = item
	}
	unresolvedKeys := make(map[string]bool, len(unresolved))
	for _, ur := range unresolved {
		if ur.SourceKey != "" && ur.ContextKey != "" {
			unresolvedKeys[ur.SourceKey+"\x00"+ur.ContextKey] = true
		}
	}

	b.mu.Lock()
	for sid, prev := range b.bindings {
		if _, ok := next[sid]; !ok && prev.SourceKey != "" && prev.ContextKey != "" {
			if unresolvedKeys[prev.SourceKey+"\x00"+prev.ContextKey] {
				next[sid] = prev
			}
		}
	}
	changed := len(next) != len(b.bindings)
	if !changed {
		for sid, item := range next {
			if !sameVoiceRegistration(b.bindings[sid], item) {
				changed = true
				break
			}
		}
	}
	b.bindings = next
	b.unresolvedRoutes = append([]UnresolvedVoiceRoute(nil), unresolved...)
	if !b.canAutoExitZeroLocked() {
		b.shouldAutoExit = false
	}
	hasUnresolved := len(b.unresolvedRoutes) > 0
	b.mu.Unlock()

	if hasUnresolved {
		b.signalUnresolvedRetry()
	}
	return changed, nil
}

// MergeBindingsSnapshot updates local bindings while preserving previously confirmed
// sessions whose route status lookup failed transiently.
func (b *ConnectorVoiceBridge) MergeBindingsSnapshot(
	sessions []BridgeSessionBinding,
	unresolved []UnresolvedVoiceRoute,
) error {
	changed, err := b.mergeBindingsSnapshot(sessions, unresolved)
	if err != nil {
		return err
	}
	b.mu.Lock()
	ws := b.activeWs
	rctx := b.runCtx
	b.mu.Unlock()
	if rctx != nil {
		b.syncPassiveObservation(rctx)
	}
	if changed && ws != nil {
		_ = b.sendHello(ws)
	}
	return nil
}

func (b *ConnectorVoiceBridge) UpdateBindings(sessions []BridgeSessionBinding) error {
	_, err := b.mergeBindingsSnapshot(sessions, nil)
	if err != nil {
		return err
	}
	b.mu.Lock()
	ws := b.activeWs
	rctx := b.runCtx
	b.mu.Unlock()
	if rctx != nil {
		b.syncPassiveObservation(rctx)
	}
	if ws != nil {
		_ = b.sendHello(ws)
	}
	return nil
}

func (b *ConnectorVoiceBridge) syncPassiveObservation(ctx context.Context) {
	obs, ok := b.opts.Adapter.(PassiveTurnObserver)
	if !ok {
		return
	}
	b.mu.Lock()
	effective := b.effectiveBindingsLocked(time.Now())
	targets := make([]BindingTarget, 0, len(effective))
	for sid := range effective {
		item, ok := b.liveBindingLocked(sid)
		if ok && item.VoiceWakeCapable && strings.TrimSpace(item.ConversationID) != "" {
			effective[sid] = item
			targets = append(targets, BindingTarget{
				SessionID:      item.SessionID,
				Generation:     item.Generation,
				ConversationID: item.ConversationID,
				ProjectDir:     item.ProjectDir,
				Platform:       item.Platform,
			})
		}
	}
	b.mu.Unlock()
	obs.SyncObservedBindings(ctx, targets, func(ev PassiveKeyboardEvent) {
		if original, ok := effective[ev.SessionID]; ok {
			ev.observed = &original
			b.emitPassiveKeyboardEvent(ev)
		}
	})
}

func (b *ConnectorVoiceBridge) emitPassiveKeyboardEvent(ev PassiveKeyboardEvent) {
	sid := strings.ToLower(strings.TrimSpace(ev.SessionID))
	tid := strings.ToLower(strings.TrimSpace(ev.TurnID))
	if !channelUUID.MatchString(sid) || !channelUUID.MatchString(tid) {
		return
	}
	isTerminal := ev.Kind == EventTurnCompleted || ev.Kind == EventTurnFailed
	b.mu.Lock()
	if b.inFlightCount[sid] > 0 {
		b.mu.Unlock()
		return
	}
	binding, ok := b.liveBindingLocked(sid)
	stale := ev.observed != nil && (ev.observed.Generation != binding.Generation || !sameVoiceRegistration(*ev.observed, binding))
	unaddressed := ev.Kind == EventOwnerMessage && (binding.Generation <= 0 || ev.UserMessageID == "" || len(ev.UserMessageID) > 128)
	if !ok || stale || unaddressed {
		b.mu.Unlock()
		return
	}
	b.seqByTurn[tid]++
	seq := b.seqByTurn[tid]
	if isTerminal {
		delete(b.seqByTurn, tid)
	}
	var ws *wsClientConn
	if b.state == BridgeReady {
		ws = b.activeWs
	}
	b.mu.Unlock()

	chars := utf8.RuneCountInString(ev.Text)
	b.logEvent(bridgeLogEntry{
		Event: "bridge.agent_event", Origin: "keyboard", SessionID: sid, TurnID: tid,
		Kind: ev.Kind, CharsLen: &chars,
	})
	payloadObj := map[string]any{
		"type":      "bridge.agent.event",
		"origin":    "keyboard",
		"sessionId": sid,
		"turnId":    tid,
		"kind":      string(ev.Kind),
		"seq":       seq,
	}
	if binding.Generation > 0 {
		payloadObj["generation"] = binding.Generation
	}
	if ev.Kind == EventOwnerMessage {
		payloadObj["userMessageId"] = ev.UserMessageID
		if ev.AtMs > 0 {
			payloadObj["atMs"] = ev.AtMs
		}
		if strings.TrimSpace(ev.UserTranscript) != "" {
			payloadObj["userTranscript"] = ev.UserTranscript
		}
	} else if strings.TrimSpace(ev.UserTranscript) != "" {
		payloadObj["userTranscript"] = strings.TrimSpace(ev.UserTranscript)
	}
	if ev.Kind == EventTurnCompleted {
		payloadObj["fullText"] = ev.Text
	} else if ev.Kind != EventOwnerMessage {
		payloadObj["text"] = ev.Text
	}
	encoded, err := json.Marshal(payloadObj)
	if err != nil {
		return
	}
	if ws != nil {
		if err := ws.writeFrame(0x1, encoded); err == nil {
			return
		}
	}
	if isTerminal || ev.Kind == EventOwnerMessage {
		b.mu.Lock()
		b.pending = append(b.pending, bufferedCompletion{
			payload:   encoded,
			expiresAt: time.Now().Add(time.Duration(b.ttlMs) * time.Millisecond),
			binding:   binding,
		})
		b.mu.Unlock()
	}
}

func (b *ConnectorVoiceBridge) reloadLocalSnapshot(ctx context.Context) (VoiceBridgeStateSnapshot, bool, error) {
	if b.opts.ReloadLocalSnapshot != nil {
		snap, err := b.opts.ReloadLocalSnapshot(ctx)
		return snap, true, err
	}
	if b.opts.ReloadLocalSessions != nil {
		list, err := b.opts.ReloadLocalSessions(ctx)
		return VoiceBridgeStateSnapshot{Bindings: list}, true, err
	}
	return VoiceBridgeStateSnapshot{}, false, nil
}

func (b *ConnectorVoiceBridge) unresolvedRetryLoop(ctx context.Context) {
	maxDelay := 15 * time.Second
	if b.opts.UnresolvedRetryDelay > maxDelay {
		maxDelay = b.opts.UnresolvedRetryDelay
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.unresolvedRetryWake:
		}
		delay := b.opts.UnresolvedRetryDelay
		for ctx.Err() == nil {
			b.mu.Lock()
			pendingRoutes := len(b.unresolvedRoutes)
			b.mu.Unlock()
			if pendingRoutes == 0 {
				break
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			snap, ok, err := b.reloadLocalSnapshot(ctx)
			if !ok {
				return
			}
			if err != nil {
				delay *= 2
				if delay > maxDelay {
					delay = maxDelay
				}
				continue
			}
			changed, merr := b.mergeBindingsSnapshot(snap.Bindings, snap.UnresolvedRoutes)
			if merr != nil {
				break
			}
			var wsToHello *wsClientConn
			var wsToClose *wsClientConn
			b.mu.Lock()
			if changed && b.activeWs != nil {
				wsToHello = b.activeWs
			}
			if b.opts.ExitWhenZeroSessions && b.sawActiveFilter && b.canAutoExitZeroLocked() {
				b.shouldAutoExit = true
				if len(b.inFlightCount) == 0 && len(b.pending) == 0 {
					wsToClose = b.activeWs
				}
			}
			stillUnresolved := len(b.unresolvedRoutes) > 0
			b.mu.Unlock()

			b.syncPassiveObservation(ctx)
			if wsToHello != nil && wsToClose == nil {
				_ = b.sendHello(wsToHello)
			}
			if wsToClose != nil {
				_ = wsToClose.Close()
			}
			if !stillUnresolved {
				break
			}
			delay *= 2
			if delay > maxDelay {
				delay = maxDelay
			}
		}
	}
}

func (b *ConnectorVoiceBridge) Run(ctx context.Context) error {
	b.mu.Lock()
	b.runCtx = ctx
	count := len(b.bindings)
	hasUnresolved := len(b.unresolvedRoutes) > 0
	b.mu.Unlock()
	b.logEvent(bridgeLogEntry{Event: "bridge.start", SessionCount: &count})
	b.syncPassiveObservation(ctx)
	loopCtx, cancelLoop := context.WithCancel(ctx)
	defer cancelLoop()
	if b.opts.ReloadLocalSnapshot != nil || b.opts.ReloadLocalSessions != nil {
		go b.unresolvedRetryLoop(loopCtx)
		if hasUnresolved {
			b.signalUnresolvedRetry()
		}
	}
	defer func() {
		b.mu.Lock()
		b.runCtx = nil
		b.mu.Unlock()
		if obs, ok := b.opts.Adapter.(PassiveTurnObserver); ok {
			obs.SyncObservedBindings(ctx, nil, b.emitPassiveKeyboardEvent)
		}
	}()
	delay := b.opts.ReconnectMinDelay
	for {
		if ctx.Err() != nil {
			b.setState(BridgeDisconnected)
			return ctx.Err()
		}
		b.setState(BridgeConnecting)
		wasReady := false
		err := b.runSingleConnection(ctx, &wasReady)
		if errors.Is(err, ErrVoiceNoBoundSessions) {
			b.setState(BridgeDisconnected)
			if b.opts.OnZeroSessions != nil {
				b.opts.OnZeroSessions()
			}
			return nil
		}
		if errors.Is(err, ErrVoiceAuthRevoked) {
			b.setState(BridgeAuthRevoked)
			if b.opts.OnZeroSessions != nil {
				b.opts.OnZeroSessions()
			}
			return ErrVoiceAuthRevoked
		}
		if ctx.Err() != nil {
			b.setState(BridgeDisconnected)
			return ctx.Err()
		}
		b.setState(BridgeDisconnected)
		if wasReady {
			delay = b.opts.ReconnectMinDelay
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
		if delay > b.opts.ReconnectMaxDelay {
			delay = b.opts.ReconnectMaxDelay
		}
	}
}

func (b *ConnectorVoiceBridge) runSingleConnection(ctx context.Context, wasReady *bool) error {
	auth, err := b.opts.AuthProvider(ctx)
	if err != nil {
		if errors.Is(err, ErrVoiceAuthRevoked) {
			return ErrVoiceAuthRevoked
		}
		if errors.Is(err, ErrVoiceAuthRequired) && b.opts.ExitWhenZeroSessions {
			return ErrVoiceNoBoundSessions
		}
		return err
	}
	ws, statusCode, err := dialBridgeWebSocket(ctx, b.opts.Endpoint, b.opts.TLSConfig, auth)
	if err != nil && statusCode == http.StatusUnauthorized && b.opts.RefreshAuthProvider != nil {
		refreshed, rerr := b.opts.RefreshAuthProvider(ctx)
		if errors.Is(rerr, ErrVoiceAuthRevoked) {
			return ErrVoiceAuthRevoked
		}
		if rerr == nil {
			ws, statusCode, err = dialBridgeWebSocket(ctx, b.opts.Endpoint, b.opts.TLSConfig, refreshed)
		}
	}
	if err != nil {
		if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
			return ErrVoiceAuthRevoked
		}
		if statusCode == http.StatusNotFound && b.opts.ExitWhenZeroSessions {
			return ErrVoiceNoBoundSessions
		}
		return err
	}
	defer ws.Close()
	b.logEvent(bridgeLogEntry{Event: "bridge.ws_connected"})
	defer b.logEvent(bridgeLogEntry{Event: "bridge.ws_disconnected"})

	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(wsKeepalivePingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = ws.Close()
				return
			case <-done:
				return
			case <-ticker.C:
				_ = ws.writeFrame(0x9, nil)
			}
		}
	}()

	b.mu.Lock()
	b.activeWs = ws
	b.reportedArchived = make(map[string]archivedReportKey)
	b.mu.Unlock()
	if b.opts.DiscoverArchivedSessions != nil || b.opts.CheckLocalArchived != nil {
		interval := b.opts.ArchiveCheckInterval
		if interval <= 0 {
			interval = defaultArchiveCheckInterval
		}
		go func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-done:
					return
				case <-ticker.C:
					b.mu.Lock()
					ready := b.state == BridgeReady && b.activeWs == ws
					b.mu.Unlock()
					if ready {
						b.checkArchivedSessions(ctx, ws)
					}
				}
			}
		}()
	}
	defer func() {
		b.mu.Lock()
		if b.activeWs == ws {
			b.activeWs = nil
			if b.state == BridgeReady {
				b.state = BridgeDisconnected
			}
		}
		b.mu.Unlock()
	}()

	if err := b.sendHello(ws); err != nil {
		return err
	}

	for {
		opcode, payload, err := ws.readMessage()
		if err != nil {
			b.mu.Lock()
			autoExit := b.shouldAutoExit && len(b.inFlightCount) == 0 && b.canAutoExitZeroLocked()
			b.mu.Unlock()
			if autoExit {
				return ErrVoiceNoBoundSessions
			}
			return err
		}
		switch opcode {
		case 0x9: // Ping
			_ = ws.writeFrame(0xA, payload)
		case 0xA: // Pong
		case 0x8: // Close
			if len(payload) >= 2 {
				code := int(binary.BigEndian.Uint16(payload[:2]))
				if code == 4401 || code == 4403 {
					return ErrVoiceAuthRevoked
				}
			}
			return io.EOF
		case 0x1: // Text JSON
			if err := b.handleServerJSON(ctx, ws, payload, wasReady); err != nil {
				if errors.Is(err, ErrVoiceAuthRevoked) {
					return ErrVoiceAuthRevoked
				}
				if errors.Is(err, ErrVoiceNoBoundSessions) {
					var closeBody [2]byte
					binary.BigEndian.PutUint16(closeBody[:], 1000)
					_ = ws.writeFrame(0x8, closeBody[:])
					return ErrVoiceNoBoundSessions
				}
			}
		}
	}
}

func (b *ConnectorVoiceBridge) sendHello(ws *wsClientConn) error {
	b.mu.Lock()
	effective := b.effectiveBindingsLocked(time.Now())
	list := make([]BridgeSessionBinding, 0, len(effective))
	for _, s := range effective {
		list = append(list, s)
	}
	b.mu.Unlock()

	frame := map[string]any{
		"type":            "bridge.hello",
		"protocolVersion": 1,
		"adapter":         string(b.opts.Adapter.AdapterKind()),
		"sessions":        list,
	}
	if b.instanceID != "" {
		frame["bridgeInstanceId"] = b.instanceID
	}
	return ws.sendJSON(frame)
}

func (b *ConnectorVoiceBridge) flushPendingCompletions(ws *wsClientConn) {
	now := time.Now()
	b.mu.Lock()
	valid := make([]bufferedCompletion, 0, len(b.pending))
	for _, item := range b.pending {
		if now.Before(item.expiresAt) {
			valid = append(valid, item)
		}
	}
	b.pending = nil
	b.mu.Unlock()

	for i, item := range valid {
		if err := ws.writeFrame(0x1, item.payload); err != nil {
			b.mu.Lock()
			b.pending = append(valid[i:], b.pending...)
			b.mu.Unlock()
			return
		}
	}
}

func sameVoiceRegistration(a, b BridgeSessionBinding) bool {
	return a.SessionID == b.SessionID && a.SourceKey == b.SourceKey && a.ContextKey == b.ContextKey &&
		a.Platform == b.Platform && a.ConversationID == b.ConversationID &&
		a.VoiceWakeCapable == b.VoiceWakeCapable && slices.Equal(a.Capabilities, b.Capabilities)
}

func (b *ConnectorVoiceBridge) handleServerJSON(ctx context.Context, ws *wsClientConn, raw []byte, wasReady *bool) error {
	var msg struct {
		Type             string                `json:"type"`
		Code             string                `json:"code"`
		TurnID           string                `json:"turnId"`
		SessionID        string                `json:"sessionId"`
		Transcript       string                `json:"transcript"`
		Origin           string                `json:"origin"`
		QuestionID       string                `json:"questionId"`
		AnswerID         string                `json:"answerId"`
		Generation       int64                 `json:"generation"`
		Policy           MidWorkPolicy         `json:"midWorkPolicy"`
		AcceptedSessions []json.RawMessage     `json:"acceptedSessions"`
		ActiveSessionIDs *[]string             `json:"activeSessionIds"`
		AccountSessions  *[]AccountSessionHint `json:"accountSessions"`
		Interrupt        *struct {
			PreviousTurnID     string `json:"previousTurnId"`
			PlayedMs           int    `json:"playedMs"`
			SpokenPrefix       string `json:"spokenPrefix"`
			WasTruncatedByUser bool   `json:"wasTruncatedByUser"`
		} `json:"interruptedContext"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil
	}

	switch msg.Type {
	case "bridge.ready", "bridge.sessions.sync":
		isReadyFrame := msg.Type == "bridge.ready"
		if isReadyFrame && wasReady != nil {
			*wasReady = true
		}
		needResendHello := false

		if !isReadyFrame {
			if snap, ok, lerr := b.reloadLocalSnapshot(ctx); ok && lerr == nil {
				if changed, merr := b.mergeBindingsSnapshot(snap.Bindings, snap.UnresolvedRoutes); merr == nil && changed {
					needResendHello = true
				}
			}
		}

		var activeFilter map[string]bool
		if msg.ActiveSessionIDs != nil {
			activeFilter = make(map[string]bool, len(*msg.ActiveSessionIDs))
			for _, id := range *msg.ActiveSessionIDs {
				activeFilter[strings.ToLower(strings.TrimSpace(id))] = true
			}
		} else if msg.AccountSessions != nil {
			activeFilter = make(map[string]bool, len(*msg.AccountSessions))
			for _, s := range *msg.AccountSessions {
				activeFilter[strings.ToLower(strings.TrimSpace(s.SessionID))] = true
			}
		}

		if activeFilter != nil {
			b.mu.Lock()
			b.sawActiveFilter = true
			if msg.AccountSessions != nil {
				previous := b.routes
				b.routes = make(map[string]AccountSessionHint)
				b.accountSessions = append([]AccountSessionHint(nil), (*msg.AccountSessions)...)
				for _, hint := range *msg.AccountSessions {
					id := strings.ToLower(hint.SessionID)
					b.routes[id] = hint
					if prev, reported := b.reportedArchived[id]; reported &&
						(prev.generation != hint.Generation || prev.sourceKey != hint.SourceKey || prev.contextKey != hint.ContextKey) {
						delete(b.reportedArchived, id)
					}
					// The service retires a registration on every generation
					// change even if the same host and keys are used again.
					if !isReadyFrame && previous[id].Generation != hint.Generation {
						if _, ok := b.liveBindingLocked(id); ok {
							needResendHello = true
						}
					}
				}
			}
			for sid := range b.reportedArchived {
				if !activeFilter[sid] {
					delete(b.reportedArchived, sid)
				}
			}
			for sid := range b.bindings {
				if !activeFilter[sid] {
					delete(b.bindings, sid)
					needResendHello = true
				}
			}
			for sid := range b.discoveredBindings {
				if !activeFilter[sid] {
					delete(b.discoveredBindings, sid)
					needResendHello = true
				}
			}
			b.mu.Unlock()
		}

		if b.opts.DiscoverAccountSessions != nil && msg.AccountSessions != nil {
			discovered := b.opts.DiscoverAccountSessions(*msg.AccountSessions)
			nextDisc := make(map[string]BridgeSessionBinding, len(discovered))
			for _, rawItem := range discovered {
				if normItem, err := b.normalizeBinding(rawItem); err == nil {
					nextDisc[normItem.SessionID] = normItem
				}
			}
			b.mu.Lock()
			for sid, next := range nextDisc {
				if _, inLocal := b.bindings[sid]; !inLocal {
					if !sameVoiceRegistration(b.discoveredBindings[sid], next) {
						needResendHello = true
					}
				}
			}
			for sid := range b.discoveredBindings {
				if _, stillThere := nextDisc[sid]; !stillThere {
					if _, inLocal := b.bindings[sid]; !inLocal {
						needResendHello = true
					}
				}
			}
			b.discoveredBindings = nextDisc
			b.mu.Unlock()
		}

		if isReadyFrame {
			b.setState(BridgeReady)
		}

		b.mu.Lock()
		totalLocal := len(b.bindings) + len(b.discoveredBindings)
		inFlight := len(b.inFlightCount)
		entry := bridgeLogEntry{Event: "bridge.sessions_sync", SessionCount: &totalLocal}
		if isReadyFrame {
			accepted := len(msg.AcceptedSessions)
			entry.Event = "bridge.ready"
			entry.AcceptedCount = &accepted
		}
		if b.opts.ExitWhenZeroSessions && activeFilter != nil && b.canAutoExitZeroLocked() {
			if inFlight == 0 && len(b.pending) == 0 {
				b.mu.Unlock()
				b.logEvent(entry)
				return ErrVoiceNoBoundSessions
			}
			b.shouldAutoExit = true
		} else if !b.canAutoExitZeroLocked() {
			b.shouldAutoExit = false
		}
		b.mu.Unlock()
		b.logEvent(entry)

		if needResendHello {
			_ = b.sendHello(ws)
		}
		b.syncPassiveObservation(ctx)
		if isReadyFrame {
			b.flushPendingCompletions(ws)
		}
		b.checkArchivedSessions(ctx, ws)
		return nil

	case "bridge.error":
		if msg.Code == "access_revoked" || msg.Code == "auth_revoked" {
			return ErrVoiceAuthRevoked
		}
		return nil

	case "bridge.turn.prewarm":
		sid := strings.ToLower(msg.SessionID)
		b.mu.Lock()
		binding, ok := b.effectiveBindingsLocked(time.Now())[sid]
		b.mu.Unlock()
		if ok && binding.VoiceWakeCapable {
			go func() {
				_ = b.opts.Adapter.Prewarm(ctx, BindingTarget{
					SessionID:      binding.SessionID,
					ConversationID: binding.ConversationID,
					ProjectDir:     binding.ProjectDir,
					Platform:       binding.Platform,
				})
			}()
		}
		return nil

	case "bridge.turn.deliver":
		// Pin targetSessionId at the start of the turn so mid-turn transfers never leak replies to another chat!
		pinnedSessionID := strings.ToLower(msg.SessionID)
		turnID := strings.ToLower(msg.TurnID)
		started := time.Now()
		chars := utf8.RuneCountInString(msg.Transcript)
		b.logEvent(bridgeLogEntry{Event: "bridge.turn_deliver", SessionID: pinnedSessionID, TurnID: turnID, CharsLen: &chars})
		policy := msg.Policy
		if policy == "" {
			policy = PolicySteer
		}
		turn := InboundVoiceTurn{
			TurnID:          turnID,
			TargetSessionID: pinnedSessionID,
			Transcript:      strings.TrimSpace(msg.Transcript),
			MidWorkPolicy:   policy,
		}
		if msg.Interrupt != nil {
			turn.InterruptedPlayedMs = msg.Interrupt.PlayedMs
			turn.InterruptedSpokenPrefix = msg.Interrupt.SpokenPrefix
			turn.InterruptedTruncated = msg.Interrupt.WasTruncatedByUser || strings.TrimSpace(msg.Interrupt.SpokenPrefix) != ""
		}
		if err := turn.Validate(); err != nil {
			b.ackTurn(ws, turn, DeliveryContextMismatch, "invalid_turn", started)
			return nil
		}

		b.mu.Lock()
		binding, ok := b.liveBindingLocked(pinnedSessionID)
		answer := msg.Origin == "question"
		addressed := answer || msg.Origin == "cabinet"
		badAnswer := answer && (!channelUUID.MatchString(msg.QuestionID) || !channelUUID.MatchString(msg.AnswerID) ||
			policy != PolicySteer || msg.Interrupt != nil)
		if badAnswer {
			b.mu.Unlock()
			b.ackTurn(ws, turn, DeliveryContextMismatch, "invalid_turn", started)
			return nil
		}
		// A binding can be missing for a moment around reconnects and session
		// sync. That is retryable, never a permanent address mismatch.
		if !ok {
			b.mu.Unlock()
			b.ackTurn(ws, turn, DeliveryRuntimeOffline, "binding_missing", started)
			return nil
		}
		invalidGeneration := msg.Generation != 0 && binding.Generation != msg.Generation
		if invalidGeneration || addressed && (msg.Generation <= 0 || !binding.CanSend) {
			b.mu.Unlock()
			b.ackTurn(ws, turn, DeliveryContextMismatch, "invalid_turn", started)
			return nil
		}
		if !binding.VoiceWakeCapable {
			b.mu.Unlock()
			b.ackTurn(ws, turn, DeliveryRuntimeOffline, "wake_disabled", started)
			return nil
		}
		key := ""
		if addressed {
			// A replay of the owner's same attempt is never a second user turn.
			key = turnID
			if answer {
				key = "answer:" + msg.AnswerID
			}
			if prior, seen := b.addressedTurns[key]; seen {
				b.mu.Unlock()
				// The first copy may have been confirmed on a lost connection.
				// While it is still running, its own ack follows on the live one.
				if prior.status != "" && prior.turnID == turnID {
					b.ackTurn(ws, turn, prior.status, "", started)
				}
				return nil
			}
			if len(b.addressedOrder) >= 1024 {
				delete(b.addressedTurns, b.addressedOrder[0])
				b.addressedOrder = b.addressedOrder[1:]
			}
			b.addressedTurns[key] = addressedOutcome{turnID: turnID}
			b.addressedOrder = append(b.addressedOrder, key)
		}
		b.inFlightCount[pinnedSessionID]++
		b.inFlightBindings[pinnedSessionID] = binding
		b.mu.Unlock()

		target := BindingTarget{
			SessionID:      pinnedSessionID,
			Generation:     binding.Generation,
			ConversationID: binding.ConversationID,
			ProjectDir:     binding.ProjectDir,
			Platform:       binding.Platform,
		}
		go b.executeTurn(ctx, target, binding, turn, started, key)
	}
	return nil
}

func (b *ConnectorVoiceBridge) executeTurn(
	ctx context.Context,
	target BindingTarget,
	pinnedBinding BridgeSessionBinding,
	turn InboundVoiceTurn,
	started time.Time,
	addressedKey string,
) {
	defer func() {
		var closeWs *wsClientConn
		b.mu.Lock()
		if b.inFlightCount[target.SessionID] <= 1 {
			delete(b.inFlightCount, target.SessionID)
			delete(b.inFlightBindings, target.SessionID)
		} else {
			b.inFlightCount[target.SessionID]--
		}
		if b.shouldAutoExit && len(b.inFlightCount) == 0 && b.canAutoExitZeroLocked() {
			closeWs = b.activeWs
		}
		b.mu.Unlock()
		if closeWs != nil {
			_ = closeWs.Close()
		}
	}()

	emit := func(kind OutboundEventKind, text string) {
		b.emitOutboundEvent(pinnedBinding, turn.TurnID, kind, text)
	}
	status, err := b.opts.Adapter.DeliverTurn(ctx, target, turn, emit)

	b.mu.Lock()
	if prior, ok := b.addressedTurns[addressedKey]; ok && addressedKey != "" && prior.turnID == turn.TurnID {
		prior.status = normalizedDeliveryStatus(status)
		b.addressedTurns[addressedKey] = prior
	}
	var ws *wsClientConn
	if b.state == BridgeReady {
		ws = b.activeWs
	}
	b.mu.Unlock()
	b.ackTurn(ws, turn, status, adapterFailureReason(status, err), started)
	if status == DeliverySessionArchived {
		b.reportArchivedSession(ctx, ws, pinnedBinding)
	}
}

func (b *ConnectorVoiceBridge) checkArchivedSessions(ctx context.Context, ws *wsClientConn) {
	if ws == nil || (b.opts.DiscoverArchivedSessions == nil && b.opts.CheckLocalArchived == nil) {
		return
	}
	b.mu.Lock()
	if b.activeWs != ws {
		b.mu.Unlock()
		return
	}
	hints := make([]AccountSessionHint, 0, len(b.accountSessions)+len(b.bindings)+len(b.discoveredBindings))
	seenHint := make(map[string]bool, len(b.accountSessions))
	for _, h := range b.accountSessions {
		sid := strings.ToLower(strings.TrimSpace(h.SessionID))
		if sid != "" {
			seenHint[sid] = true
			hints = append(hints, h)
		}
	}
	held := make(map[string]BridgeSessionBinding, len(b.bindings)+len(b.discoveredBindings))
	for sid, item := range b.discoveredBindings {
		held[sid] = item
		if !seenHint[sid] && item.SourceKey != "" && item.ContextKey != "" {
			seenHint[sid] = true
			hints = append(hints, AccountSessionHint{
				SessionID:  item.SessionID,
				SourceKey:  item.SourceKey,
				ContextKey: item.ContextKey,
				Generation: item.Generation,
			})
		}
	}
	for sid, item := range b.bindings {
		held[sid] = item
		if !seenHint[sid] && item.SourceKey != "" && item.ContextKey != "" {
			seenHint[sid] = true
			hints = append(hints, AccountSessionHint{
				SessionID:  item.SessionID,
				SourceKey:  item.SourceKey,
				ContextKey: item.ContextKey,
				Generation: item.Generation,
			})
		}
	}
	b.mu.Unlock()

	matched := make(map[string]BridgeSessionBinding)
	if b.opts.DiscoverArchivedSessions != nil && len(hints) > 0 {
		for _, item := range b.opts.DiscoverArchivedSessions(hints) {
			sid := strings.ToLower(strings.TrimSpace(item.SessionID))
			if channelUUID.MatchString(sid) {
				item.SessionID = sid
				matched[sid] = item
			}
		}
	}
	if b.opts.CheckLocalArchived != nil && len(held) > 0 {
		archivedIDs := b.opts.CheckLocalArchived()
		for sid, item := range held {
			if _, already := matched[sid]; already {
				continue
			}
			plat := normalizePlatformKey(item.Platform)
			convID := strings.ToLower(strings.TrimSpace(item.ConversationID))
			if (plat == "" || plat == "codex") && convID != "" && archivedIDs[convID] {
				matched[sid] = item
			}
		}
	}
	if len(matched) == 0 {
		return
	}
	b.emitArchivedSessions(ctx, ws, matched, true)
}

func (b *ConnectorVoiceBridge) reportArchivedSession(ctx context.Context, ws *wsClientConn, binding BridgeSessionBinding) {
	sid := strings.ToLower(strings.TrimSpace(binding.SessionID))
	if !channelUUID.MatchString(sid) {
		return
	}
	binding.SessionID = sid
	b.emitArchivedSessions(ctx, ws, map[string]BridgeSessionBinding{sid: binding}, false)
}

func (b *ConnectorVoiceBridge) emitArchivedSessions(
	ctx context.Context,
	ws *wsClientConn,
	matched map[string]BridgeSessionBinding,
	requireSameWs bool,
) {
	type archivedNotice struct {
		sid        string
		sourceKey  string
		contextKey string
	}
	var notices []archivedNotice
	removedAny := false

	b.mu.Lock()
	if requireSameWs && b.activeWs != ws {
		b.mu.Unlock()
		return
	}
	if ws == nil && b.state == BridgeReady {
		ws = b.activeWs
	}
	if b.reportedArchived == nil {
		b.reportedArchived = make(map[string]archivedReportKey)
	}
	sids := make([]string, 0, len(matched))
	for sid := range matched {
		sids = append(sids, sid)
	}
	slices.Sort(sids)
	for _, sid := range sids {
		item := matched[sid]
		if _, ok := b.bindings[sid]; ok {
			delete(b.bindings, sid)
			removedAny = true
		}
		if _, ok := b.discoveredBindings[sid]; ok {
			delete(b.discoveredBindings, sid)
			removedAny = true
		}
		delete(b.inFlightBindings, sid)
		gen := item.Generation
		sourceKey := item.SourceKey
		contextKey := item.ContextKey
		if hint, ok := b.routes[sid]; ok {
			gen = hint.Generation
			if hint.SourceKey != "" {
				sourceKey = hint.SourceKey
			}
			if hint.ContextKey != "" {
				contextKey = hint.ContextKey
			}
		}
		key := archivedReportKey{generation: gen, sourceKey: sourceKey, contextKey: contextKey}
		if ws != nil {
			if prev, dup := b.reportedArchived[sid]; !dup || prev != key {
				b.reportedArchived[sid] = key
				notices = append(notices, archivedNotice{
					sid:        sid,
					sourceKey:  sourceKey,
					contextKey: contextKey,
				})
			}
		}
	}
	b.mu.Unlock()

	for _, n := range notices {
		frame := map[string]any{
			"type":      "bridge.session.archived",
			"sessionId": n.sid,
		}
		if n.sourceKey != "" {
			frame["sourceKey"] = n.sourceKey
		}
		if n.contextKey != "" {
			frame["contextKey"] = n.contextKey
		}
		_ = ws.sendJSON(frame)
		b.logEvent(bridgeLogEntry{Event: "bridge.session_archived", SessionID: n.sid})
	}
	if removedAny {
		if ctx != nil {
			b.syncPassiveObservation(ctx)
		}
		if ws != nil {
			_ = b.sendHello(ws)
		}
	}
}

// Adapter errors may contain arbitrary server output. Only these codes can
// cross the ACK and diagnostic boundaries, even for wrapped errors.
func adapterFailureReason(status VoiceDeliveryStatus, err error) string {
	if status == DeliveryContextMismatch {
		return "invalid_conversation_id"
	}
	if status == DeliverySessionArchived {
		return "session_archived"
	}
	if errors.Is(err, errAdapterMissing) {
		return "adapter_missing"
	}
	if errors.Is(err, errCLINoWaiter) {
		return "cli_no_waiter"
	}
	var diagnostic interface{ Reason() string }
	if errors.As(err, &diagnostic) {
		reason := diagnostic.Reason()
		switch reason {
		case "codex_binary_missing", "codex_spawn_failed", "codex_dial_failed",
			"codex_initialize_failed", "codex_thread_resume_failed", "codex_turn_start_failed",
			"codex_steer_failed", "rpc_timeout", "transport_closed", deliveryNoteCodexThreadLockedQueued:
			return reason
		}
	}
	return ""
}

// deliveryNoteCodexThreadLockedQueued accompanies a positive delivery that
// went through Codex's own queue. Only the diagnostic log records it.
const deliveryNoteCodexThreadLockedQueued = "codex_thread_locked_queued"

func normalizedDeliveryStatus(status VoiceDeliveryStatus) VoiceDeliveryStatus {
	switch status {
	case DeliveryStartedIdle, DeliveryInjectedSteer, DeliveryQueued, DeliveryInterruptedAndStarted,
		DeliveryContextMismatch, DeliveryRuntimeOffline, DeliverySessionArchived:
		return status
	}
	return DeliveryRuntimeOffline
}

func (b *ConnectorVoiceBridge) ackTurn(ws *wsClientConn, turn InboundVoiceTurn, status VoiceDeliveryStatus, reason string, started time.Time) {
	logReason := reason
	switch status {
	case DeliveryStartedIdle, DeliveryInjectedSteer, DeliveryQueued, DeliveryInterruptedAndStarted:
		reason = ""
		if logReason != deliveryNoteCodexThreadLockedQueued {
			logReason = ""
		}
	case DeliveryContextMismatch, DeliveryRuntimeOffline, DeliverySessionArchived:
	default:
		status = DeliveryRuntimeOffline
	}
	if reason == deliveryNoteCodexThreadLockedQueued {
		// A note is not a failure reason.
		reason, logReason = "", ""
	}
	// Do not reflect arbitrary strings supplied in malformed ID fields.
	if !channelUUID.MatchString(turn.TurnID) {
		turn.TurnID = ""
	}
	if !channelUUID.MatchString(turn.TargetSessionID) {
		turn.TargetSessionID = ""
	}
	duration := time.Since(started).Milliseconds()
	b.logEvent(bridgeLogEntry{
		Event: "bridge.turn_ack", TurnID: turn.TurnID, SessionID: turn.TargetSessionID,
		DeliveryStatus: status, Reason: logReason, DurationMs: &duration,
	})
	if ws != nil {
		_ = ws.sendJSON(struct {
			Type           string              `json:"type"`
			TurnID         string              `json:"turnId"`
			SessionID      string              `json:"sessionId"`
			DeliveryStatus VoiceDeliveryStatus `json:"deliveryStatus"`
			Reason         string              `json:"reason,omitempty"`
		}{"bridge.turn.ack", turn.TurnID, turn.TargetSessionID, status, reason})
	}
}

func (b *ConnectorVoiceBridge) emitOutboundEvent(
	pinnedBinding BridgeSessionBinding,
	turnID string,
	kind OutboundEventKind,
	text string,
) {
	isTerminal := kind == EventTurnCompleted || kind == EventTurnFailed
	b.mu.Lock()
	b.seqByTurn[turnID]++
	seq := b.seqByTurn[turnID]
	if isTerminal {
		delete(b.seqByTurn, turnID)
	}
	var ws *wsClientConn
	if b.state == BridgeReady {
		ws = b.activeWs
	}
	b.mu.Unlock()

	chars := utf8.RuneCountInString(text)
	b.logEvent(bridgeLogEntry{
		Event: "bridge.agent_event", Origin: "voice", SessionID: pinnedBinding.SessionID, TurnID: turnID,
		Kind: kind, CharsLen: &chars,
	})
	payloadObj := map[string]any{
		"type":      "bridge.agent.event",
		"sessionId": pinnedBinding.SessionID,
		"turnId":    turnID,
		"kind":      string(kind),
		"seq":       seq,
	}
	if pinnedBinding.Generation > 0 {
		payloadObj["generation"] = pinnedBinding.Generation
	}
	if kind == EventTurnCompleted {
		payloadObj["fullText"] = text
	} else {
		payloadObj["text"] = text
	}
	encoded, err := json.Marshal(payloadObj)
	if err != nil {
		return
	}

	if ws != nil {
		if err := ws.writeFrame(0x1, encoded); err == nil {
			return
		}
	}
	if isTerminal {
		b.mu.Lock()
		b.pending = append(b.pending, bufferedCompletion{
			payload:   encoded,
			expiresAt: time.Now().Add(time.Duration(b.ttlMs) * time.Millisecond),
			binding:   pinnedBinding,
		})
		b.mu.Unlock()
	}
}

type wsClientConn struct {
	conn     net.Conn
	reader   *bufio.Reader
	writeMu  sync.Mutex
	fragOp   byte
	fragBuf  bytes.Buffer
	fragOpen bool
}

func dialBridgeWebSocket(ctx context.Context, endpoint string, tlsCfg *tls.Config, auth VoiceBridgeAuth) (*wsClientConn, int, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, 0, err
	}
	scheme := strings.ToLower(u.Scheme)
	var httpScheme string
	var defaultPort string
	switch scheme {
	case "wss", "https":
		scheme = "wss"
		httpScheme = "https"
		defaultPort = "443"
	case "ws", "http":
		scheme = "ws"
		httpScheme = "http"
		defaultPort = "80"
	default:
		return nil, 0, fmt.Errorf("unsupported voice bridge scheme %q", u.Scheme)
	}

	host := u.Hostname()
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	addr := net.JoinHostPort(host, port)
	path := u.EscapedPath()
	if path == "" || path == "/" {
		path = ConnectorVoiceWSPath
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}

	dialCtx, cancelDial := context.WithTimeout(ctx, wsHandshakeTimeout)
	defer cancelDial()

	var dialer net.Dialer
	rawConn, err := dialer.DialContext(dialCtx, "tcp", addr)
	if err != nil {
		return nil, 0, err
	}
	conn := rawConn
	if scheme == "wss" {
		cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
		if tlsCfg != nil {
			cfg = tlsCfg.Clone()
			if cfg.ServerName == "" {
				cfg.ServerName = host
			}
		}
		tlsConn := tls.Client(rawConn, cfg)
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			_ = rawConn.Close()
			return nil, 0, err
		}
		conn = tlsConn
	}

	_ = conn.SetDeadline(time.Now().Add(wsHandshakeTimeout))
	handshakeDone := make(chan struct{})
	go func() {
		select {
		case <-dialCtx.Done():
			_ = conn.Close()
		case <-handshakeDone:
		}
	}()
	finishHandshake := func() {
		close(handshakeDone)
		_ = conn.SetDeadline(time.Time{})
	}

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		finishHandshake()
		_ = conn.Close()
		return nil, 0, err
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	headers := make(http.Header)
	headers.Set("Host", u.Host)
	headers.Set("Upgrade", "websocket")
	headers.Set("Connection", "Upgrade")
	headers.Set("Sec-WebSocket-Key", wsKey)
	headers.Set("Sec-WebSocket-Version", "13")

	if len(auth.PrivateKey) == ed25519.PrivateKeySize && auth.KeyID != "" {
		signTarget := fmt.Sprintf("%s://%s%s", httpScheme, u.Host, path)
		signedReq, err := SignRequestWithMethod(dialCtx, http.MethodGet, signTarget, "application/json", nil, auth.PrivateKey, auth.KeyID, auth.BearerToken)
		if err != nil {
			finishHandshake()
			_ = conn.Close()
			return nil, 0, err
		}
		for _, h := range []string{"Authorization", "Content-Type", "Content-Digest", "Signature-Input", "Signature"} {
			headers.Set(h, signedReq.Header.Get(h))
		}
	} else if auth.BearerToken != "" {
		headers.Set("Authorization", "Bearer "+auth.BearerToken)
	}

	var reqBuf strings.Builder
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", u.Host)
	for k, vals := range headers {
		if strings.EqualFold(k, "Host") {
			continue
		}
		for _, v := range vals {
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
		}
	}
	reqBuf.WriteString("\r\n")

	if _, err := conn.Write([]byte(reqBuf.String())); err != nil {
		finishHandshake()
		_ = conn.Close()
		return nil, 0, err
	}

	br := bufio.NewReaderSize(conn, 32*1024)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		finishHandshake()
		_ = conn.Close()
		return nil, 0, err
	}
	parts := strings.Fields(statusLine)
	if len(parts) < 2 {
		finishHandshake()
		_ = conn.Close()
		return nil, 0, errors.New("malformed HTTP upgrade status")
	}
	statusCode, _ := strconv.Atoi(parts[1])
	respHeaders := make(http.Header)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			finishHandshake()
			_ = conn.Close()
			return nil, statusCode, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if idx := strings.IndexByte(line, ':'); idx > 0 {
			respHeaders.Add(strings.TrimSpace(line[:idx]), strings.TrimSpace(line[idx+1:]))
		}
	}
	finishHandshake()
	if statusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, statusCode, fmt.Errorf("voice bridge upgrade rejected with HTTP %d", statusCode)
	}
	expectedAcceptSum := sha1.Sum([]byte(wsKey + wsMagicGUID))
	expectedAccept := base64.StdEncoding.EncodeToString(expectedAcceptSum[:])
	if respHeaders.Get("Sec-WebSocket-Accept") != expectedAccept {
		_ = conn.Close()
		return nil, statusCode, errors.New("invalid Sec-WebSocket-Accept header")
	}
	return &wsClientConn{conn: conn, reader: br}, statusCode, nil
}

func (c *wsClientConn) Close() error {
	return c.conn.Close()
}

func (c *wsClientConn) sendJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeFrame(0x1, raw)
}

func (c *wsClientConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var header [14]byte
	header[0] = 0x80 | (opcode & 0x0F)
	hlen := 2
	plen := len(payload)
	switch {
	case plen < 126:
		header[1] = 0x80 | byte(plen)
	case plen <= 65535:
		header[1] = 0x80 | 126
		binary.BigEndian.PutUint16(header[2:4], uint16(plen))
		hlen = 4
	default:
		header[1] = 0x80 | 127
		binary.BigEndian.PutUint64(header[2:10], uint64(plen))
		hlen = 10
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(header[hlen:hlen+4], mask[:])
	hlen += 4

	frame := make([]byte, hlen+plen)
	copy(frame[:hlen], header[:hlen])
	for i := 0; i < plen; i++ {
		frame[hlen+i] = payload[i] ^ mask[i&3]
	}
	_, err := c.conn.Write(frame)
	return err
}

func (c *wsClientConn) readRawFrame() (bool, byte, []byte, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(wsReadIdleTimeout))
	var head [2]byte
	if _, err := io.ReadFull(c.reader, head[:]); err != nil {
		return false, 0, nil, err
	}
	fin := (head[0] & 0x80) != 0
	if (head[0] & 0x70) != 0 {
		return false, 0, nil, errors.New("unsupported RFC 6455 RSV bits")
	}
	opcode := head[0] & 0x0F
	masked := (head[1] & 0x80) != 0
	plen := uint64(head[1] & 0x7F)
	switch plen {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.reader, ext[:]); err != nil {
			return false, 0, nil, err
		}
		plen = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.reader, ext[:]); err != nil {
			return false, 0, nil, err
		}
		plen = binary.BigEndian.Uint64(ext[:])
	}
	if plen > wsMaxMessageBytes {
		return false, 0, nil, errors.New("WebSocket frame exceeds 8 MiB limit")
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.reader, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload := make([]byte, int(plen))
	if plen > 0 {
		if _, err := io.ReadFull(c.reader, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i&3]
			}
		}
	}
	return fin, opcode, payload, nil
}

// readMessage reassembles RFC 6455 fragmented data frames while returning control frames immediately.
func (c *wsClientConn) readMessage() (byte, []byte, error) {
	for {
		fin, opcode, payload, err := c.readRawFrame()
		if err != nil {
			return 0, nil, err
		}
		if opcode >= 0x8 {
			if !fin {
				return 0, nil, errors.New("fragmented WebSocket control frame")
			}
			return opcode, payload, nil
		}
		if opcode == 0x0 {
			if !c.fragOpen {
				return 0, nil, errors.New("unexpected WebSocket continuation frame")
			}
			if c.fragBuf.Len()+len(payload) > wsMaxMessageBytes {
				return 0, nil, errors.New("assembled WebSocket message exceeds 8 MiB limit")
			}
			c.fragBuf.Write(payload)
			if fin {
				op := c.fragOp
				out := append([]byte(nil), c.fragBuf.Bytes()...)
				c.fragBuf.Reset()
				c.fragOpen = false
				return op, out, nil
			}
			continue
		}
		if c.fragOpen {
			return 0, nil, errors.New("interleaved non-control WebSocket frame before FIN")
		}
		if fin {
			return opcode, payload, nil
		}
		c.fragOpen = true
		c.fragOp = opcode
		c.fragBuf.Reset()
		c.fragBuf.Write(payload)
	}
}
