package core

import (
	"encoding/json"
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
	if b.logPath == "" {
		return
	}
	entry.Timestamp = time.Now().UTC()
	entry.SessionID = shortBridgeID(entry.SessionID)
	entry.TurnID = shortBridgeID(entry.TurnID)
	if kind := b.opts.Adapter.AdapterKind(); ValidAdapterKind(kind) {
		entry.Adapter = kind
	}
	switch entry.Kind {
	case EventInterTickProgress, EventAssistantDelta, EventTurnCompleted, EventTurnFailed:
	default:
		entry.Kind = ""
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	appendBridgeLog(b.logPath, append(data, '\n'))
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
