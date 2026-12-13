package claude

import (
	"strings"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

const (
	defaultChannelTimeout = 100 * time.Millisecond
	defaultConfirmWindow  = 5 * time.Second
	channelWatchInterval  = 100 * time.Millisecond
)

// ConfigureChannel overrides the channel rendezvous directory, the probe/push budget and
// the window after which an unconfirmed push falls back to `--resume`. An empty dir
// keeps the default; zero durations keep the defaults.
func (a *VoiceAdapter) ConfigureChannel(dir string, timeout, confirmWindow time.Duration) {
	a.chMu.Lock()
	defer a.chMu.Unlock()
	a.channelDir = dir
	if timeout > 0 {
		a.channelTimeout = timeout
	}
	if confirmWindow > 0 {
		a.confirmWindow = confirmWindow
	}
}

func (a *VoiceAdapter) channelSettings() (dir string, timeout, confirmWindow time.Duration) {
	a.chMu.Lock()
	defer a.chMu.Unlock()
	if a.channelDisabled {
		return "", a.channelTimeout, a.confirmWindow
	}
	return a.channelDir, a.channelTimeout, a.confirmWindow
}

func (a *VoiceAdapter) channelDirectory() string {
	a.chMu.Lock()
	disabled, dir := a.channelDisabled, a.channelDir
	a.chMu.Unlock()
	if disabled {
		return ""
	}
	if dir != "" {
		return dir
	}
	dir, err := defaultChannelDir()
	if err != nil {
		return ""
	}
	return dir
}

func (a *VoiceAdapter) lookupChannelConv(norm string) *channelConv {
	a.chMu.Lock()
	defer a.chMu.Unlock()
	return a.chConvs[norm]
}

func (a *VoiceAdapter) channelConvFor(norm string) *channelConv {
	a.chMu.Lock()
	defer a.chMu.Unlock()
	if a.chConvs == nil {
		a.chConvs = make(map[string]*channelConv)
	}
	conv := a.chConvs[norm]
	if conv == nil {
		conv = newChannelConv(norm)
		a.chConvs[norm] = conv
	}
	return conv
}

// routeChannelLine lets a passive keyboard watcher hand a JSONL line to channel routing.
func (a *VoiceAdapter) routeChannelLine(convID string, line []byte, now time.Time) bool {
	conv := a.lookupChannelConv(strings.ToLower(strings.TrimSpace(convID)))
	if conv == nil {
		return false
	}
	return conv.route(line, now)
}

// liveChannel returns a probed endpoint of an interactive session that can receive
// channel notifications, or nil when the conversation must use the `--resume` worker.
func (a *VoiceAdapter) liveChannel(norm string) *channelEndpoint {
	dir := a.channelDirectory()
	if dir == "" {
		return nil
	}
	_, timeout, _ := a.channelSettings()
	ep, err := dialChannel(dir, norm, timeout)
	if err != nil {
		return nil
	}
	// Claude Code registers a channel only with --channels or the development flag; a
	// parent started without it would drop every notification silently.
	if ep.info.ChannelFlag == channelFlagAbsent {
		ep.close()
		return nil
	}
	if conv := a.lookupChannelConv(norm); conv != nil {
		conv.mu.Lock()
		deaf := conv.deaf[ep.info.Nonce]
		conv.mu.Unlock()
		if deaf {
			ep.close()
			return nil
		}
	}
	a.mu.Lock()
	w := a.workers[norm]
	a.mu.Unlock()
	if w != nil && !w.isClosed() && w.pid() > 0 && w.pid() == ep.info.PPID {
		// `nearic mcp` of our own headless worker: never a live interactive session.
		ep.close()
		return nil
	}
	return ep
}

// retireIdleWorker closes a headless `--resume` worker once the interactive session is
// live so two Claude processes never continue the same conversation. A worker in the
// middle of a turn keeps it and reports false.
func (a *VoiceAdapter) retireIdleWorker(norm string) bool {
	a.mu.Lock()
	w := a.workers[norm]
	if w == nil || w.isClosed() {
		a.mu.Unlock()
		return true
	}
	if w.isBusy() {
		a.mu.Unlock()
		return false
	}
	delete(a.workers, norm)
	a.mu.Unlock()
	_ = w.proc.Close()
	return true
}

func (a *VoiceAdapter) deliverViaChannel(
	session core.BindingTarget,
	norm string,
	turn core.InboundVoiceTurn,
	emit core.VoiceTurnEventSink,
) (core.VoiceDeliveryStatus, bool) {
	ep := a.liveChannel(norm)
	if ep == nil {
		return "", false
	}
	defer ep.close()
	if !a.retireIdleWorker(norm) {
		return "", false
	}
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	if closed {
		return "", false
	}

	conv := a.channelConvFor(norm)
	now := time.Now()
	ct := &channelTurn{
		turnID:   strings.ToLower(turn.TurnID),
		content:  strings.TrimSpace(turn.FormatTurnUserText()),
		session:  session,
		turn:     turn,
		emit:     emit,
		endpoint: ep.info.Nonce,
		pushedAt: now,
		lastAt:   now,
	}
	// Register the pending turn and claim the watcher in one step so an idle watcher
	// cannot exit between them; a new watcher pins its JSONL offset before the push.
	conv.mu.Lock()
	othersBusy := conv.active != nil || len(conv.pending) > 0
	busy := conv.busyLocked(now)
	conv.pending = append(conv.pending, ct)
	needStart := !conv.watching
	if needStart {
		conv.watching = true
		conv.idleSince = time.Time{}
	}
	conv.mu.Unlock()
	if needStart {
		tail := newJSONLTail(norm)
		tailBusy := false
		if tail.path != "" {
			tailBusy = transcriptTailBusy(tail.path, now)
		}
		conv.mu.Lock()
		conv.busy = tailBusy
		conv.lastLineAt = now
		conv.mu.Unlock()
		busy = othersBusy || tailBusy
		go a.runChannelWatcher(conv, tail)
	}

	meta := map[string]string{"turn_id": ct.turnID, "input": "voice"}
	if turn.InterruptedPlayedMs > 0 || turn.InterruptedSpokenPrefix != "" || turn.InterruptedTruncated {
		meta["barge_in"] = "true"
	}
	if err := ep.push(ct.content, meta); err != nil {
		conv.removePending(ct)
		return "", false
	}
	// Claude Code queues channel events that arrive mid-turn and handles them on its
	// next turn, so steer and interrupt degrade to an honest queued status.
	if busy {
		return core.DeliveryQueued, true
	}
	return core.DeliveryStartedIdle, true
}

func (a *VoiceAdapter) runChannelWatcher(conv *channelConv, tail *jsonlTail) {
	ticker := time.NewTicker(channelWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-a.baseCtx.Done():
			conv.mu.Lock()
			conv.watching = false
			conv.mu.Unlock()
			return
		case <-ticker.C:
		}
		now := time.Now()
		for _, line := range tail.poll() {
			conv.route(line, now)
		}
		_, _, confirmWindow := a.channelSettings()
		fallbacks, _ := conv.tick(now, confirmWindow)
		for _, fb := range fallbacks {
			go a.fallbackToWorker(fb.turn)
		}
		conv.mu.Lock()
		if conv.active == nil && len(conv.pending) == 0 && !conv.idleSince.IsZero() && now.Sub(conv.idleSince) > channelWatcherLinger {
			conv.watching = false
			conv.mu.Unlock()
			return
		}
		conv.mu.Unlock()
	}
}

// fallbackToWorker delivers a turn the live session never showed through `--resume`.
func (a *VoiceAdapter) fallbackToWorker(t *channelTurn) {
	_, err := a.deliverViaWorker(a.baseCtx, t.session, strings.ToLower(strings.TrimSpace(t.session.ConversationID)), t.turn, t.emit)
	if err != nil && t.emit != nil {
		t.emit(core.EventTurnFailed, "claude runtime unavailable")
	}
}

// HasLiveChannel reports whether an interactive Claude Code session currently accepts
// channel pushes for the conversation.
func (a *VoiceAdapter) HasLiveChannel(convID string) bool {
	norm := strings.ToLower(strings.TrimSpace(convID))
	if !claudeUUID.MatchString(norm) {
		return false
	}
	ep := a.liveChannel(norm)
	if ep == nil {
		return false
	}
	ep.close()
	return true
}

func (a *VoiceAdapter) failChannelTurns() {
	a.chMu.Lock()
	convs := make([]*channelConv, 0, len(a.chConvs))
	for _, c := range a.chConvs {
		convs = append(convs, c)
	}
	a.chMu.Unlock()
	for _, c := range convs {
		c.failAll("claude runtime disconnected")
	}
}
