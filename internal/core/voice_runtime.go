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
)

type OutboundEventKind string

const (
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
	case AdapterCodex, AdapterClaudeCode, AdapterOpenClaw, AdapterRemoteWebReadonly:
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
	case AdapterCodex, AdapterClaudeCode, AdapterOpenClaw:
		return true
	default:
		return false
	}
}

// BridgeSessionBinding describes one local conversation attached to ConnectorVoiceBridge.
type BridgeSessionBinding struct {
	SessionID        string   `json:"sessionId"`
	SourceKey        string   `json:"sourceKey"`
	ContextKey       string   `json:"contextKey"`
	ConversationID   string   `json:"-"`
	ProjectDir       string   `json:"-"`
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
	SessionID      string
	ConversationID string
	ProjectDir     string
}
