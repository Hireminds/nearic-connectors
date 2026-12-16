package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

// IsVoiceTurnActive reports whether a turn with a voice sink is currently
// executing on the conversation. Keyboard turns tracked from a shared owner do
// not count: the transcript observer voices them.
func (a *VoiceAdapter) IsVoiceTurnActive(rawThreadID string) bool {
	convID, ok := normalizeThreadID(rawThreadID)
	if !ok {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.activeByConv[convID]
	return st != nil && st.emit != nil
}

func (a *VoiceAdapter) stopAllObservers() {
	a.obsMu.Lock()
	defer a.obsMu.Unlock()
	for k, cancel := range a.observers {
		delete(a.observers, k)
		cancel()
	}
}

// SyncObservedBindings watches local Codex conversation JSONL transcripts for bound sessions
// so keyboard-initiated turns stream speech events to Nearic BOX without duplicating voice turns.
func (a *VoiceAdapter) SyncObservedBindings(
	ctx context.Context,
	bindings []core.BindingTarget,
	sink core.PassiveTurnEventSink,
) {
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	if closed {
		a.stopAllObservers()
		return
	}

	if sink == nil {
		bindings = nil
	}
	desired := make(map[string]core.BindingTarget, len(bindings))
	for _, b := range bindings {
		convID, ok := normalizeThreadID(b.ConversationID)
		if !ok || strings.TrimSpace(b.SessionID) == "" {
			continue
		}
		b.ConversationID = convID
		b.SessionID = strings.ToLower(strings.TrimSpace(b.SessionID))
		key := b.SessionID + ":" + convID + ":" + strconv.FormatInt(b.Generation, 10)
		desired[key] = b
	}

	a.obsMu.Lock()
	if a.observers == nil {
		a.observers = make(map[string]context.CancelFunc)
	}
	for k, cancel := range a.observers {
		if strings.HasPrefix(k, lockQueueWatcherPrefix) {
			// Queued voice turns keep their watcher until they finish.
			continue
		}
		if _, keep := desired[k]; !keep {
			delete(a.observers, k)
			cancel()
		}
	}
	for k, target := range desired {
		if _, running := a.observers[k]; running {
			continue
		}
		watchCtx, cancel := context.WithCancel(ctx)
		a.observers[k] = cancel
		go a.watchConversationJSONL(watchCtx, target, sink, false)
	}
	a.obsMu.Unlock()
}

func findCodexTranscriptFile(convID string) string {
	var roots []string
	if codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME")); codexHome != "" {
		roots = append(roots, filepath.Join(codexHome, "sessions"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		roots = append(roots, filepath.Join(home, ".codex", "sessions"))
	}
	suffix := convID + ".jsonl"
	var found string
	var latestMod time.Time
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			nameLower := strings.ToLower(d.Name())
			if strings.HasSuffix(nameLower, suffix) {
				if info, ierr := d.Info(); ierr == nil {
					if found == "" || info.ModTime().After(latestMod) {
						found = path
						latestMod = info.ModTime()
					}
				} else if found == "" {
					found = path
				}
			}
			return nil
		})
	}
	return found
}

// rolloutTurnMode decides who speaks a rollout turn.
type rolloutTurnMode int

const (
	// rolloutPassive: a keyboard turn voiced through the passive sink.
	rolloutPassive rolloutTurnMode = iota
	// rolloutSuppressed: a turn that already speaks through a voice sink.
	rolloutSuppressed
	// rolloutRouted: a voice turn queued for another owner; its events go to
	// the sink of the queued voice turn.
	rolloutRouted
)

type codexPassiveTurnState struct {
	// Tail watermark is independent of individual turns.
	since  time.Time
	turnID string
	// rolloutTurnID is the turn ID written by Codex, empty if this observer
	// joined the turn after its task_started line.
	rolloutTurnID string
	inputOrdinal  int
	userText      string
	finalText     string
	emittedFinal  bool
	seenItemIDs   map[string]bool
	mode          rolloutTurnMode
	route         *lockQueuedTurn
}

func (s *codexPassiveTurnState) reset() {
	s.turnID = ""
	s.rolloutTurnID = ""
	s.inputOrdinal = 0
	s.userText = ""
	s.finalText = ""
	s.emittedFinal = false
	s.seenItemIDs = make(map[string]bool)
	s.mode = rolloutPassive
	s.route = nil
}

func (s *codexPassiveTurnState) ensureTurnID(candidate string) string {
	if s.turnID != "" {
		return s.turnID
	}
	norm := strings.ToLower(strings.TrimSpace(candidate))
	if threadID.MatchString(norm) {
		s.turnID = norm
		s.rolloutTurnID = norm
	} else {
		s.turnID = core.NewOperationID()
	}
	if s.seenItemIDs == nil {
		s.seenItemIDs = make(map[string]bool)
	}
	return s.turnID
}

func extractCodexContentText(items []struct {
	Type string `json:"type"`
	Text string `json:"text"`
}) string {
	var parts []string
	for _, item := range items {
		if t := strings.TrimSpace(item.Text); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// watchConversationJSONL tails the rollout transcript of a conversation from
// its current end. With untilDrained it stops once no voice turn of this
// conversation waits in Codex's queue.
func (a *VoiceAdapter) watchConversationJSONL(
	ctx context.Context,
	target core.BindingTarget,
	sink core.PassiveTurnEventSink,
	untilDrained bool,
) {
	path, offset := transcriptTailStart(target.ConversationID)
	a.watchConversationFrom(ctx, target, sink, untilDrained, path, offset)
}

// transcriptTailStart returns the rollout file of a conversation and its
// current size, so only lines written from now on are observed.
func transcriptTailStart(convID string) (string, int64) {
	path := findCodexTranscriptFile(convID)
	var offset int64
	if path != "" {
		if st, err := os.Stat(path); err == nil {
			offset = st.Size()
		}
	}
	return path, offset
}

func (a *VoiceAdapter) watchConversationFrom(
	ctx context.Context,
	target core.BindingTarget,
	sink core.PassiveTurnEventSink,
	untilDrained bool,
	path string,
	offset int64,
) {
	var partial bytes.Buffer
	state := &codexPassiveTurnState{since: time.Now(), seenItemIDs: make(map[string]bool)}
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		if path == "" {
			path = findCodexTranscriptFile(target.ConversationID)
			if path == "" {
				if untilDrained && a.lockWatcherDrained(target.ConversationID) {
					return
				}
				continue
			}
			offset = 0
		}

		st, err := os.Stat(path)
		if err == nil && st.Size() < offset {
			offset = 0
			partial.Reset()
		}
		if err == nil && st.Size() > offset {
			if f, err := os.Open(path); err == nil {
				if _, err := f.Seek(offset, io.SeekStart); err == nil {
					chunk, _ := io.ReadAll(io.LimitReader(f, 2*1024*1024))
					offset += int64(len(chunk))
					partial.Write(chunk)
				}
				_ = f.Close()
			}
		}

		for {
			raw := partial.Bytes()
			nl := bytes.IndexByte(raw, '\n')
			if nl < 0 {
				break
			}
			line := append([]byte(nil), raw[:nl]...)
			partial.Next(nl + 1)
			a.consumeCodexTranscriptLine(target, line, state, sink)
		}
		if untilDrained && a.lockWatcherDrained(target.ConversationID) {
			return
		}
	}
}

func (a *VoiceAdapter) consumeCodexTranscriptLine(
	target core.BindingTarget,
	line []byte,
	state *codexPassiveTurnState,
	sink core.PassiveTurnEventSink,
) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var entry struct {
		Timestamp string `json:"timestamp"`
		Type      string `json:"type"`
		Payload   struct {
			Type             string `json:"type"`
			ID               string `json:"id"`
			TurnID           string `json:"turn_id"`
			Role             string `json:"role"`
			Phase            string `json:"phase"`
			Message          string `json:"message"`
			Source           string `json:"source"`
			LastAgentMessage string `json:"last_agent_message"`
			Content          []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &entry) != nil {
		return
	}
	convID := target.ConversationID
	sessionID := target.SessionID
	// suppressIfVoiceOwned switches a keyboard turn to silence once a voice
	// sink owns it (voice turn or voice steer into a keyboard turn).
	suppressIfVoiceOwned := func() bool {
		if state.mode == rolloutPassive && a.rolloutVoiceOwned(convID, state.rolloutTurnID) {
			state.mode = rolloutSuppressed
		}
		return state.mode == rolloutSuppressed
	}

	switch entry.Type {
	case "event_msg":
		switch entry.Payload.Type {
		case "task_started":
			state.reset()
			state.ensureTurnID(entry.Payload.TurnID)
			suppressIfVoiceOwned()
		case "user_message":
			// Public input events exclude the system instructions and injected context
			// that can also be encoded as response_item with role "user".
			// task_started is required: only a complete turn gives a stable
			// input position across file tails, reconnects and equal timestamps.
			state.inputOrdinal++
			if sessionID == "" || state.rolloutTurnID == "" || state.mode != rolloutPassive || suppressIfVoiceOwned() {
				return
			}
			switch entry.Payload.Source {
			case "", "keyboard", "user", "cli", "vscode":
			default:
				return
			}
			var atMs int64
			if entry.Timestamp != "" {
				at, err := time.Parse(time.RFC3339Nano, entry.Timestamp)
				if err != nil || at.Before(state.since) {
					return
				}
				atMs = at.UnixMilli()
			}
			text := entry.Payload.Message
			if _, owned := a.claimLockQueuedForRollout(convID, state.rolloutTurnID, text, false); owned {
				return
			}
			if strings.TrimSpace(text) == "" {
				return
			}
			state.userText = text
			sink(core.PassiveKeyboardEvent{SessionID: sessionID, TurnID: state.turnID, Kind: core.EventOwnerMessage,
				UserMessageID: state.rolloutTurnID + ":" + strconv.Itoa(state.inputOrdinal), AtMs: atMs, UserTranscript: text})
		case "turn_aborted":
			if state.mode == rolloutRouted && a.finishLockQueued(state.route) {
				state.route.emit(core.EventTurnFailed, "codex turn interrupted")
			}
			state.reset()
		case "task_complete":
			finalText := strings.TrimSpace(state.finalText)
			if finalText == "" {
				finalText = strings.TrimSpace(entry.Payload.LastAgentMessage)
			}
			if state.mode == rolloutRouted {
				if a.finishLockQueued(state.route) {
					if !state.emittedFinal && finalText != "" {
						state.route.emit(core.EventAssistantDelta, finalText)
					}
					state.route.emit(core.EventTurnCompleted, finalText)
				}
				state.reset()
				return
			}
			if state.rolloutTurnID == "" {
				if norm := strings.ToLower(strings.TrimSpace(entry.Payload.TurnID)); threadID.MatchString(norm) {
					state.rolloutTurnID = norm
				}
			}
			if finalText == "" || suppressIfVoiceOwned() {
				state.reset()
				return
			}
			tid := state.ensureTurnID(entry.Payload.TurnID)
			if !state.emittedFinal {
				sink(core.PassiveKeyboardEvent{
					SessionID:      sessionID,
					TurnID:         tid,
					UserTranscript: state.userText,
					Kind:           core.EventAssistantDelta,
					Text:           finalText,
				})
			}
			sink(core.PassiveKeyboardEvent{
				SessionID:      sessionID,
				TurnID:         tid,
				UserTranscript: state.userText,
				Kind:           core.EventTurnCompleted,
				Text:           finalText,
			})
			state.reset()
		}

	case "response_item":
		if entry.Payload.Type == "message" && entry.Payload.Role == "user" {
			txt := extractCodexContentText(entry.Payload.Content)
			if txt == "" {
				return
			}
			if state.emittedFinal && state.mode != rolloutRouted {
				state.reset()
			}
			state.ensureTurnID("")
			state.userText = txt
			if state.mode != rolloutRouted {
				route, owned := a.claimLockQueuedForRollout(convID, state.rolloutTurnID, txt, sessionID == "")
				switch {
				case route != nil:
					state.mode = rolloutRouted
					state.route = route
				case owned:
					state.mode = rolloutSuppressed
				default:
					suppressIfVoiceOwned()
				}
			}
			return
		}
		if (entry.Payload.Type == "message" && entry.Payload.Role == "assistant") || entry.Payload.Type == "agent_message" {
			txt := extractCodexContentText(entry.Payload.Content)
			if txt == "" {
				return
			}
			itemKey := entry.Payload.ID + ":" + entry.Payload.Phase + ":" + txt
			if state.seenItemIDs[itemKey] {
				return
			}
			tid := state.ensureTurnID("")
			state.seenItemIDs[itemKey] = true
			if state.mode == rolloutRouted {
				if entry.Payload.Phase == "commentary" {
					state.route.emit(core.EventInterTickProgress, txt)
				} else {
					state.finalText = txt
					state.emittedFinal = true
					state.route.emit(core.EventAssistantDelta, txt)
				}
				return
			}
			if suppressIfVoiceOwned() {
				return
			}
			if entry.Payload.Phase == "commentary" {
				sink(core.PassiveKeyboardEvent{
					SessionID:      sessionID,
					TurnID:         tid,
					UserTranscript: state.userText,
					Kind:           core.EventInterTickProgress,
					Text:           txt,
				})
			} else {
				state.finalText = txt
				state.emittedFinal = true
				sink(core.PassiveKeyboardEvent{
					SessionID:      sessionID,
					TurnID:         tid,
					UserTranscript: state.userText,
					Kind:           core.EventAssistantDelta,
					Text:           txt,
				})
			}
		}
	}
}
