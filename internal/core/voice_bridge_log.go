package core

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const voiceBridgeLogLimit = 1 << 20

// All bridge instances in the process share one file per profile.
var voiceBridgeLogMu sync.Mutex

// Keep inputs separate from wire frames. Free-form text, errors, routes and
// credentials have no field here. Only validated UUID prefixes are recorded.
type bridgeLogEntry struct {
	Timestamp      time.Time           `json:"ts"`
	Event          string              `json:"event"`
	Adapter        AdapterKind         `json:"adapter,omitempty"`
	Platform       string              `json:"platform,omitempty"`
	HTTPStatus     int                 `json:"httpStatus,omitempty"`
	SessionID      string              `json:"sessionId,omitempty"`
	TurnID         string              `json:"turnId,omitempty"`
	DeliveryStatus VoiceDeliveryStatus `json:"deliveryStatus,omitempty"`
	Reason         string              `json:"reason,omitempty"`
	AcceptedCount  *int                `json:"acceptedCount,omitempty"`
	SessionCount   *int                `json:"sessionCount,omitempty"`
	DurationMs     *int64              `json:"durationMs,omitempty"`
	Origin         string              `json:"origin,omitempty"`
	Kind           OutboundEventKind   `json:"kind,omitempty"`
	CharsLen       *int                `json:"charsLen,omitempty"`
}

func voiceBridgeLogPath() string {
	dir, err := privateRouteDirectory()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "voice-bridge.jsonl")
}

func shortBridgeID(id string) string {
	if channelUUID.MatchString(id) {
		return id[:8]
	}
	return ""
}

func (b *ConnectorVoiceBridge) logEvent(entry bridgeLogEntry) {
	entry.SessionID = shortBridgeID(entry.SessionID)
	entry.TurnID = shortBridgeID(entry.TurnID)
	if kind := b.opts.Adapter.AdapterKind(); ValidAdapterKind(kind) {
		entry.Adapter = kind
	}
	switch entry.Kind {
	case EventOwnerMessage, EventInterTickProgress, EventAssistantDelta, EventTurnCompleted, EventTurnFailed:
	default:
		entry.Kind = ""
	}
	writeBridgeLog(b.logPath, entry)
}

func logRouteStatusError(platform string, err error) {
	switch platform {
	case "terminal", "portable", "codex", "claude", "openclaw":
	default:
		platform = "unknown"
	}
	entry := bridgeLogEntry{Event: "bridge.route_status_error", Platform: platform, Reason: "request_failed"}
	var response *sessionResponseError
	if errors.As(err, &response) && response.status >= 100 && response.status <= 599 {
		entry.HTTPStatus = response.status
	}
	var network net.Error
	switch {
	case errors.Is(err, context.Canceled):
		entry.Reason = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		entry.Reason = "timeout"
	case errors.Is(err, errSessionResponse), errors.Is(err, errConnectorResponseTooLarge):
		entry.Reason = "invalid_response"
	case errors.As(err, &network):
		entry.Reason = "network"
	}
	writeBridgeLog(voiceBridgeLogPath(), entry)
}

func writeBridgeLog(path string, entry bridgeLogEntry) {
	if path == "" {
		return
	}
	entry.Timestamp = time.Now().UTC()
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	appendBridgeLog(path, append(data, '\n'))
}

// Logging is best effort. Never follow a symlink or write to a shared file.
func appendBridgeLog(path string, line []byte) {
	voiceBridgeLogMu.Lock()
	defer voiceBridgeLogMu.Unlock()
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
		if err != nil {
			return
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || !privateRoutePath(info, info.Mode().Perm()) || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			f.Close()
			return
		}
		if info.Mode().Perm() != 0600 && f.Chmod(0600) != nil {
			f.Close()
			return
		}
		if info.Size()+int64(len(line)) <= voiceBridgeLogLimit {
			_, _ = f.Write(line)
			f.Close()
			return
		}
		f.Close()
		if os.Rename(path, path+".1") != nil {
			return
		}
	}
}
