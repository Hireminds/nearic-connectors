package codex

import (
	"context"
	"strings"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

// FIXME(codex-desktop-active-writer): Local macOS ChatGPT.app currently runs a private stdio app-server without app-server-control.sock and holds an exclusive flock on open threads (openai/codex#62082, #67425, #15299). Remove this 0-10s SQLite queue fallback once local ChatGPT.app migrates to app-server-daemon.
//
// When thread/resume fails with -32600 "already has an active writer", the
// voice turn goes to Codex's persistent per-thread queue with
// thread/queue/add. The owning process polls that queue (every 10 s in Codex
// 0.177) and starts an ordinary turn from it. That turn is visible only in the
// rollout transcript, so the transcript observer routes it to the voice sink
// of the queued turn instead of voicing it again as a keyboard turn.

// lockQueuedTurn is a voice turn waiting in Codex's queue of a thread owned by
// another process.
type lockQueuedTurn struct {
	convID string
	text   string
	emit   core.VoiceTurnEventSink
	timer  *time.Timer
	// rolloutTurnID is set once the owner starts the turn.
	rolloutTurnID string
}

// enqueueForLockedThread hands the voice turn to the owner of a locked thread.
func (a *VoiceAdapter) enqueueForLockedThread(
	ctx context.Context,
	convID string,
	turn core.InboundVoiceTurn,
	emit core.VoiceTurnEventSink,
) (core.VoiceDeliveryStatus, error) {
	text := turn.FormatTurnUserText()
	clientID := strings.ToLower(strings.TrimSpace(turn.TurnID))
	if !threadID.MatchString(clientID) {
		clientID = core.NewOperationID()
	}
	if emit == nil {
		emit = func(core.OutboundEventKind, string) {}
	}
	item := &lockQueuedTurn{
		convID: convID,
		text:   strings.TrimSpace(text),
		emit:   emit,
	}
	// Register before the request: a shared owner may start the queued turn
	// within milliseconds.
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return core.DeliveryRuntimeOffline, deliveryError("transport_closed", context.Canceled)
	}
	a.lockQueued[convID] = append(a.lockQueued[convID], item)
	a.armLockQueueExpiryLocked(item)
	a.mu.Unlock()
	a.ensureLockQueueWatcher(convID)

	if _, err := a.rpcCall(ctx, "thread/queue/add", map[string]any{
		"threadId":            convID,
		"clientUserMessageId": clientID,
		"input": []map[string]any{{
			"type": "text",
			"text": text,
		}},
	}); err != nil {
		a.mu.Lock()
		a.removeLockQueuedLocked(item)
		a.mu.Unlock()
		return a.deliveryFailureStatus(convID, err), deliveryError("codex_thread_resume_failed", err)
	}
	// The bridge logs this code for a positive ACK; it never reaches the ACK.
	return core.DeliveryStartedIdle, &VoiceDeliveryError{reason: "codex_thread_locked_queued"}
}

func (a *VoiceAdapter) armLockQueueExpiryLocked(item *lockQueuedTurn) {
	ttl := a.lockQueueTTL
	if ttl <= 0 {
		ttl = defaultLockQueueTTL
	}
	item.timer = time.AfterFunc(ttl, func() {
		a.mu.Lock()
		if item.rolloutTurnID != "" {
			// The owner already picked up this item.
			a.mu.Unlock()
			return
		}
		removed := a.removeLockQueuedLocked(item)
		a.mu.Unlock()
		if removed {
			item.emit(core.EventTurnFailed, "codex queued turn was not picked up")
		}
	})
}

func (a *VoiceAdapter) removeLockQueuedLocked(item *lockQueuedTurn) bool {
	list := a.lockQueued[item.convID]
	for i, candidate := range list {
		if candidate == item {
			if item.timer != nil {
				item.timer.Stop()
			}
			list = append(list[:i:i], list[i+1:]...)
			if len(list) == 0 {
				delete(a.lockQueued, item.convID)
			} else {
				a.lockQueued[item.convID] = list
			}
			return true
		}
	}
	return false
}

func (a *VoiceAdapter) hasLockQueued(convID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.lockQueued[convID]) > 0
}

// claimVoiceAppTurnLocked remembers a Codex turn that already speaks through a
// voice sink.
func (a *VoiceAdapter) claimVoiceAppTurnLocked(appTurnID string) {
	norm := strings.ToLower(strings.TrimSpace(appTurnID))
	if norm == "" {
		return
	}
	now := time.Now()
	for id, at := range a.voiceAppTurns {
		if now.Sub(at) > voiceAppTurnTTL {
			delete(a.voiceAppTurns, id)
		}
	}
	a.voiceAppTurns[norm] = now
}

func (a *VoiceAdapter) rememberFinishedTurnLocked(appTurnID string) {
	if appTurnID == "" {
		return
	}
	now := time.Now()
	for id, at := range a.finishedTurns {
		if now.Sub(at) > voiceAppTurnTTL {
			delete(a.finishedTurns, id)
		}
	}
	a.finishedTurns[appTurnID] = now
}

func (a *VoiceAdapter) finishedTurnLocked(appTurnID string) bool {
	_, ok := a.finishedTurns[appTurnID]
	return ok
}

// rolloutVoiceOwned reports whether the transcript observer must stay silent
// for this rollout turn: it already speaks through a voice sink.
func (a *VoiceAdapter) rolloutVoiceOwned(convID, rolloutTurnID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if norm := strings.ToLower(strings.TrimSpace(rolloutTurnID)); norm != "" {
		if _, ok := a.voiceAppTurns[norm]; ok {
			return true
		}
		if st := a.activeByConv[convID]; st != nil && st.appTurnID != "" {
			return st.emit != nil && strings.EqualFold(st.appTurnID, norm)
		}
	}
	st := a.activeByConv[convID]
	return st != nil && st.emit != nil
}

// Only the dedicated watcher claims a queued voice turn. A passive observer
// can disappear on rebind and must never own an in-flight reply. Match the
// full submitted text, including any barge-in context, never a substring.
func (a *VoiceAdapter) claimLockQueuedForRollout(convID, rolloutTurnID, userText string, dedicated bool) (route *lockQueuedTurn, owned bool) {
	text := strings.TrimSpace(userText)
	norm := strings.ToLower(strings.TrimSpace(rolloutTurnID))
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.voiceAppTurns[norm]; ok {
		return nil, true
	}
	for _, item := range a.lockQueued[convID] {
		if item.text != text || item.rolloutTurnID != "" {
			continue
		}
		if !dedicated {
			return nil, true
		}
		item.rolloutTurnID = norm
		if item.rolloutTurnID == "" {
			item.rolloutTurnID = core.NewOperationID()
		}
		if item.timer != nil {
			item.timer.Stop()
		}
		a.claimVoiceAppTurnLocked(item.rolloutTurnID)
		return item, true
	}
	return nil, false
}

// finishLockQueued removes a routed turn and reports whether this caller owns
// its terminal event.
func (a *VoiceAdapter) finishLockQueued(item *lockQueuedTurn) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.removeLockQueuedLocked(item)
}

const lockQueueWatcherPrefix = "queued:"

// A locked turn outlives passive binding changes. Start tailing before the
// queue RPC so an immediate reply cannot fall before the initial offset.
func (a *VoiceAdapter) ensureLockQueueWatcher(convID string) {
	a.obsMu.Lock()
	defer a.obsMu.Unlock()
	if a.observers == nil {
		a.observers = make(map[string]context.CancelFunc)
	}
	key := lockQueueWatcherPrefix + convID
	if _, running := a.observers[key]; running || a.baseCtx.Err() != nil {
		return
	}
	ctx, cancel := context.WithCancel(a.baseCtx)
	a.observers[key] = cancel
	path, offset := transcriptTailStart(convID)
	go func() {
		defer cancel()
		a.watchConversationFrom(ctx, core.BindingTarget{ConversationID: convID}, func(core.PassiveKeyboardEvent) {}, true, path, offset)
	}()
}

// Check for new arrivals and unregister atomically with respect to ensureLockQueueWatcher.
func (a *VoiceAdapter) lockWatcherDrained(convID string) bool {
	a.obsMu.Lock()
	defer a.obsMu.Unlock()
	if a.hasLockQueued(convID) {
		return false
	}
	delete(a.observers, lockQueueWatcherPrefix+convID)
	return true
}
