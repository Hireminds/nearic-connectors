package core

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

type AdapterKind string

const (
	AdapterAuto              AdapterKind = "auto"
	AdapterCodex             AdapterKind = "codex"
	AdapterClaudeCode        AdapterKind = "claude_code"
	AdapterOpenClaw          AdapterKind = "openclaw"
	AdapterRemoteWebReadonly AdapterKind = "remote_web_readonly"
)

type BridgeConnectionState string

const (
	BridgeDisconnected BridgeConnectionState = "disconnected"
	BridgeConnecting   BridgeConnectionState = "connecting"
	BridgeReady        BridgeConnectionState = "ready"
	BridgeAuthRevoked  BridgeConnectionState = "auth_revoked"
)

type MidWorkPolicy string

const (
	PolicySteer     MidWorkPolicy = "steer"
	PolicyQueue     MidWorkPolicy = "queue"
	PolicyInterrupt MidWorkPolicy = "interrupt"
)

type VoiceProgressMode string

const (
	ProgressOff  VoiceProgressMode = "off"
	ProgressAuto VoiceProgressMode = "auto"
	ProgressAll  VoiceProgressMode = "all"
)

type VoiceDeliveryStatus string

const (
	DeliveryStartedIdle           VoiceDeliveryStatus = "started_idle"
	DeliveryInjectedSteer         VoiceDeliveryStatus = "injected_steer"
	DeliveryQueued                VoiceDeliveryStatus = "queued"
	DeliveryInterruptedAndStarted VoiceDeliveryStatus = "interrupted_and_started"
	DeliveryRuntimeOffline        VoiceDeliveryStatus = "runtime_offline"
	DeliveryContextMismatch       VoiceDeliveryStatus = "context_mismatch"
	DeliverySessionArchived       VoiceDeliveryStatus = "session_archived"
)

type OutboundEventKind string

const (
	EventOwnerMessage      OutboundEventKind = "owner_message"
	EventInterTickProgress OutboundEventKind = "inter_tick_progress"
	EventAssistantDelta    OutboundEventKind = "assistant_delta"
	EventTurnCompleted     OutboundEventKind = "turn_completed"
	EventTurnFailed        OutboundEventKind = "turn_failed"
)

var (
	opaqueVoiceKeyPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,128}$`)
	wakeWordIDPattern     = regexp.MustCompile(`^[a-z0-9_-]{2,31}$`)
)

func ValidAdapterKind(kind AdapterKind) bool {
	switch kind {
	case AdapterAuto, AdapterCodex, AdapterClaudeCode, AdapterOpenClaw, AdapterRemoteWebReadonly:
		return true
	default:
		return false
	}
}

func ValidMidWorkPolicy(p MidWorkPolicy) bool {
	switch p {
	case PolicySteer, PolicyQueue, PolicyInterrupt:
		return true
	default:
		return false
	}
}

func ValidVoiceProgressMode(m VoiceProgressMode) bool {
	switch m {
	case ProgressOff, ProgressAuto, ProgressAll:
		return true
	default:
		return false
	}
}

func ValidWakeWordID(id string) bool {
	return wakeWordIDPattern.MatchString(id)
}

func IsSurfaceVoiceWakeCapable(kind AdapterKind) bool {
	switch kind {
	case AdapterAuto, AdapterCodex, AdapterClaudeCode, AdapterOpenClaw:
		return true
	default:
		return false
	}
}

// BridgeSessionBinding describes one local conversation attached to ConnectorVoiceBridge.
type BridgeSessionBinding struct {
	Application      string   `json:"application,omitempty"`
	CanSend          bool     `json:"canSend,omitempty"`
	Generation       int64    `json:"-"`
	SessionID        string   `json:"sessionId"`
	SourceKey        string   `json:"sourceKey"`
	ContextKey       string   `json:"contextKey"`
	ConversationID   string   `json:"-"`
	ProjectDir       string   `json:"-"`
	Platform         string   `json:"-"`
	VoiceWakeCapable bool     `json:"voiceWakeCapable"`
	Capabilities     []string `json:"capabilities,omitempty"`
}

func (b BridgeSessionBinding) Validate() error {
	if !channelUUID.MatchString(strings.ToLower(b.SessionID)) {
		return errors.New("invalid BridgeSessionBinding.sessionId")
	}
	if !opaqueVoiceKeyPattern.MatchString(b.SourceKey) {
		return errors.New("invalid BridgeSessionBinding.sourceKey")
	}
	if !opaqueVoiceKeyPattern.MatchString(b.ContextKey) {
		return errors.New("invalid BridgeSessionBinding.contextKey")
	}
	return nil
}

// InboundVoiceTurn represents a transcribed utterance delivered by Nearic Service.
type InboundVoiceTurn struct {
	TurnID                  string              `json:"turnId"`
	TargetSessionID         string              `json:"targetSessionId"`
	Transcript              string              `json:"transcript"`
	MidWorkPolicy           MidWorkPolicy       `json:"midWorkPolicy"`
	InterruptedSpokenPrefix string              `json:"interruptedSpokenPrefix,omitempty"`
	InterruptedPlayedMs     int                 `json:"interruptedPlayedMs,omitempty"`
	InterruptedTruncated    bool                `json:"interruptedTruncated,omitempty"`
	DeliveryStatus          VoiceDeliveryStatus `json:"deliveryStatus,omitempty"`
}

func (t InboundVoiceTurn) Validate() error {
	if !channelUUID.MatchString(strings.ToLower(t.TurnID)) {
		return errors.New("invalid InboundVoiceTurn.turnId")
	}
	if !channelUUID.MatchString(strings.ToLower(t.TargetSessionID)) {
		return errors.New("invalid InboundVoiceTurn.targetSessionId")
	}
	trimmed := strings.TrimSpace(t.Transcript)
	if len(trimmed) == 0 || len([]rune(trimmed)) > 8000 {
		return errors.New("invalid InboundVoiceTurn.transcript")
	}
	if !ValidMidWorkPolicy(t.MidWorkPolicy) {
		return errors.New("invalid InboundVoiceTurn.midWorkPolicy")
	}
	if len([]rune(t.InterruptedSpokenPrefix)) > 4000 {
		return errors.New("invalid InboundVoiceTurn.interruptedSpokenPrefix")
	}
	if t.InterruptedPlayedMs < 0 || t.InterruptedPlayedMs > 3_600_000 {
		return errors.New("invalid InboundVoiceTurn.interruptedPlayedMs")
	}
	return nil
}

// FormatTurnUserText attaches concise spoken-interruption context for the agent when Barge-in truncated the previous reply.
func (t InboundVoiceTurn) FormatTurnUserText() string {
	clean := strings.TrimSpace(t.Transcript)
	prefix := strings.TrimSpace(t.InterruptedSpokenPrefix)
	seconds := float64(t.InterruptedPlayedMs) / 1000.0
	if prefix != "" {
		return fmt.Sprintf("[Предыдущий устный ответ был перебит владельцем после %.1f с на словах: «%s»]\n%s", seconds, prefix, clean)
	}
	if t.InterruptedTruncated {
		return fmt.Sprintf("[Предыдущий устный ответ был перебит владельцем после %.1f с]\n%s", seconds, clean)
	}
	return clean
}

// OutboundDeltaEvent carries native assistant streaming chunks or inter-tick progress to Nearic Service.
type OutboundDeltaEvent struct {
	SessionID string            `json:"sessionId"`
	TurnID    string            `json:"turnId"`
	Kind      OutboundEventKind `json:"kind"`
	Seq       int               `json:"seq"`
	Text      string            `json:"text,omitempty"`
	FullText  string            `json:"fullText,omitempty"`
}

// VoiceSessionControl represents an idempotent voiceSettings control command.
type VoiceSessionControl struct {
	RequestID     string            `json:"requestId"`
	DeviceID      string            `json:"deviceId,omitempty"`
	VoiceProgress VoiceProgressMode `json:"voiceProgress,omitempty"`
	MidWorkPolicy MidWorkPolicy     `json:"midWorkPolicy,omitempty"`
	WakeWordID    string            `json:"wakeWordId,omitempty"`
}

func (c VoiceSessionControl) Validate() error {
	if c.RequestID != "" && !channelUUID.MatchString(strings.ToLower(c.RequestID)) {
		return errors.New("invalid VoiceSessionControl.requestId")
	}
	if c.DeviceID != "" && !channelUUID.MatchString(strings.ToLower(c.DeviceID)) {
		return errors.New("invalid VoiceSessionControl.deviceId")
	}
	if c.VoiceProgress != "" && !ValidVoiceProgressMode(c.VoiceProgress) {
		return errors.New("invalid VoiceSessionControl.voiceProgress")
	}
	if c.MidWorkPolicy != "" && !ValidMidWorkPolicy(c.MidWorkPolicy) {
		return errors.New("invalid VoiceSessionControl.midWorkPolicy")
	}
	if c.WakeWordID != "" && !ValidWakeWordID(c.WakeWordID) {
		return errors.New("invalid VoiceSessionControl.wakeWordId")
	}
	return nil
}

// VoiceTurnEventSink emits native runtime events back to ConnectorVoiceBridge.
type VoiceTurnEventSink func(kind OutboundEventKind, text string)

// VoiceRuntimeAdapter bridges ConnectorVoiceBridge to a specific live client conversation runtime.
type VoiceRuntimeAdapter interface {
	AdapterKind() AdapterKind
	Capabilities() []string
	Prewarm(ctx context.Context, session BindingTarget) error
	DeliverTurn(ctx context.Context, session BindingTarget, turn InboundVoiceTurn, emit VoiceTurnEventSink) (VoiceDeliveryStatus, error)
}

// BindingTarget pairs the server session UUID with the local host conversation identifier.
type BindingTarget struct {
	Generation     int64
	SessionID      string
	ConversationID string
	ProjectDir     string
	Platform       string
}

// PassiveKeyboardEvent represents an agent event emitted by a local keyboard-initiated turn
// on an active bound conversation so Nearic BOX speaks replies even when the user typed in chat.
type PassiveKeyboardEvent struct {
	UserMessageID  string
	AtMs           int64
	observed       *BridgeSessionBinding
	SessionID      string
	TurnID         string
	UserTranscript string
	Kind           OutboundEventKind
	Text           string
}

// PassiveTurnEventSink forwards passive keyboard-turn events to ConnectorVoiceBridge.
type PassiveTurnEventSink func(ev PassiveKeyboardEvent)

// PassiveTurnObserver is an optional extension implemented by local runtime adapters
// to observe keyboard-initiated turns on bound conversations without duplicating voice turns.
type PassiveTurnObserver interface {
	SyncObservedBindings(ctx context.Context, bindings []BindingTarget, sink PassiveTurnEventSink)
}

// MultiVoiceAdapter multiplexes a single background daemon across multiple local runtimes (e.g. Codex + Claude Code).
type MultiVoiceAdapter struct {
	adapters map[string]VoiceRuntimeAdapter
	closers  []func() error
	caps     []string
}

func NewMultiVoiceAdapter(adapters map[string]VoiceRuntimeAdapter, closers ...func() error) *MultiVoiceAdapter {
	seenCap := make(map[string]bool)
	var caps []string
	norm := make(map[string]VoiceRuntimeAdapter, len(adapters))
	for k, a := range adapters {
		if a == nil {
			continue
		}
		key := normalizePlatformKey(k)
		norm[key] = a
		for _, c := range a.Capabilities() {
			if !seenCap[c] {
				seenCap[c] = true
				caps = append(caps, c)
			}
		}
	}
	return &MultiVoiceAdapter{
		adapters: norm,
		closers:  closers,
		caps:     caps,
	}
}

func normalizePlatformKey(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claude", "claude_code", "claude-code":
		return "claude"
	case "codex":
		return "codex"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func (m *MultiVoiceAdapter) AdapterKind() AdapterKind {
	return AdapterAuto
}

func (m *MultiVoiceAdapter) Capabilities() []string {
	return append([]string(nil), m.caps...)
}

func (m *MultiVoiceAdapter) resolveAdapter(session BindingTarget) VoiceRuntimeAdapter {
	key := normalizePlatformKey(session.Platform)
	if key == "" && session.ConversationID != "" {
		key = DetectLocalConversationPlatform(session.ConversationID)
	}
	if a, ok := m.adapters[key]; ok {
		return a
	}
	if a, ok := m.adapters["cli"]; ok {
		return a
	}
	if a, ok := m.adapters["codex"]; ok && key == "" {
		return a
	}
	return nil
}

func (m *MultiVoiceAdapter) Prewarm(ctx context.Context, session BindingTarget) error {
	a := m.resolveAdapter(session)
	if a == nil {
		return nil
	}
	return a.Prewarm(ctx, session)
}

var errAdapterMissing = errors.New("no matching local runtime adapter for session")

func (m *MultiVoiceAdapter) DeliverTurn(
	ctx context.Context,
	session BindingTarget,
	turn InboundVoiceTurn,
	emit VoiceTurnEventSink,
) (VoiceDeliveryStatus, error) {
	a := m.resolveAdapter(session)
	if a == nil {
		return DeliveryRuntimeOffline, errAdapterMissing
	}
	return a.DeliverTurn(ctx, session, turn, emit)
}

func (m *MultiVoiceAdapter) SyncObservedBindings(ctx context.Context, bindings []BindingTarget, sink PassiveTurnEventSink) {
	byAdapter := make(map[VoiceRuntimeAdapter][]BindingTarget, len(m.adapters))
	for _, a := range m.adapters {
		if a != nil {
			byAdapter[a] = nil
		}
	}
	for _, b := range bindings {
		a := m.resolveAdapter(b)
		if a != nil {
			byAdapter[a] = append(byAdapter[a], b)
		}
	}
	for a, list := range byAdapter {
		if obs, ok := a.(PassiveTurnObserver); ok {
			obs.SyncObservedBindings(ctx, list, sink)
		}
	}
}

func (m *MultiVoiceAdapter) Close() error {
	var firstErr error
	for _, fn := range m.closers {
		if fn != nil {
			if err := fn(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}
