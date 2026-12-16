package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

func (w *claudeSessionWorker) isBusy() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.busy || len(w.queue) > 0
}

// IsVoiceTurnActive reports whether a voice-initiated turn is currently executing on the
// conversation, either in a headless `--resume` worker or over the live Claude channel.
func (a *VoiceAdapter) IsVoiceTurnActive(convID string) bool {
	norm := strings.ToLower(strings.TrimSpace(convID))
	a.mu.Lock()
	w := a.workers[norm]
	a.mu.Unlock()
	if w != nil && w.isBusy() {
		return true
	}
	if conv := a.lookupChannelConv(norm); conv != nil {
		return conv.isActive()
	}
	return false
}

func (a *VoiceAdapter) stopAllObservers() {
	a.obsMu.Lock()
	defer a.obsMu.Unlock()
	for k, cancel := range a.observers {
		delete(a.observers, k)
		cancel()
	}
}

// SyncObservedBindings watches local Claude Code conversation JSONL files for bound sessions
// so keyboard-initiated turns stream speech events to Nearic BOX without duplicating voice turns.
func (a *VoiceAdapter) SyncObservedBindings(
	ctx context.Context,
	bindings []core.BindingTarget,
	sink core.PassiveTurnEventSink,
) {
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	if closed || sink == nil {
		a.stopAllObservers()
		return
	}

	desired := make(map[string]core.BindingTarget, len(bindings))
	for _, b := range bindings {
		convID := strings.TrimSpace(b.ConversationID)
		if !core.ValidClaudeConversationID(convID) || strings.TrimSpace(b.SessionID) == "" {
			continue
		}
		b.ConversationID = convID
		b.SessionID = strings.ToLower(strings.TrimSpace(b.SessionID))
		key := b.SessionID + ":" + strings.ToLower(convID) + ":" + strconv.FormatInt(b.Generation, 10)
		desired[key] = b
	}

	a.obsMu.Lock()
	if a.observers == nil {
		a.observers = make(map[string]context.CancelFunc)
	}
	for k, cancel := range a.observers {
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
		go a.watchConversationJSONL(watchCtx, target, sink)
	}
	a.obsMu.Unlock()
}

func findClaudeTranscriptFile(convID string) string {
	var roots []string
	if cfgDir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); cfgDir != "" {
		roots = append(roots, filepath.Join(cfgDir, "projects"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		roots = append(roots, filepath.Join(home, ".claude", "projects"))
	}
	targetName := strings.ToLower(convID) + ".jsonl"
	var found string
	var latestMod time.Time
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if strings.ToLower(d.Name()) == targetName {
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

type claudePassiveTurnState struct {
	conversationID string
	since          time.Time
	turnID         string
	userText       string
	pendingMsgID   string
	pendingText    string
	pendingAt      time.Time
	seenProgress   map[string]bool
	seenCompleted  map[string]bool
}

func (s *claudePassiveTurnState) reset() {
	s.turnID = ""
	s.userText = ""
	s.pendingMsgID = ""
	s.pendingText = ""
	s.pendingAt = time.Time{}
	s.seenProgress = make(map[string]bool)
	s.seenCompleted = make(map[string]bool)
}

func (s *claudePassiveTurnState) ensureTurnID() string {
	if s.turnID == "" {
		s.turnID = core.NewOperationID()
	}
	if s.seenProgress == nil {
		s.seenProgress = make(map[string]bool)
	}
	if s.seenCompleted == nil {
		s.seenCompleted = make(map[string]bool)
	}
	return s.turnID
}

func (s *claudePassiveTurnState) flushPendingFinalIfDue(now time.Time, sessionID string, sink core.PassiveTurnEventSink) {
	if s.pendingText == "" || s.pendingAt.IsZero() || now.Sub(s.pendingAt) < 320*time.Millisecond {
		return
	}
	txt := s.pendingText
	msgID := s.pendingMsgID
	s.pendingText = ""
	s.pendingMsgID = ""
	s.pendingAt = time.Time{}
	tid := s.ensureTurnID()
	if s.seenCompleted[msgID+":"+txt] {
		return
	}
	s.seenCompleted[msgID+":"+txt] = true
	sink(core.PassiveKeyboardEvent{
		SessionID:      sessionID,
		TurnID:         tid,
		UserTranscript: s.userText,
		Kind:           core.EventAssistantDelta,
		Text:           txt,
	})
	sink(core.PassiveKeyboardEvent{
		SessionID:      sessionID,
		TurnID:         tid,
		UserTranscript: s.userText,
		Kind:           core.EventTurnCompleted,
		Text:           txt,
	})
	s.reset()
}

func (a *VoiceAdapter) watchConversationJSONL(
	ctx context.Context,
	target core.BindingTarget,
	sink core.PassiveTurnEventSink,
) {
	tail := newJSONLTail(target.ConversationID)
	state := &claudePassiveTurnState{conversationID: target.ConversationID, since: time.Now()}
	state.reset()
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if a.IsVoiceTurnActive(target.ConversationID) {
				state.reset()
			} else {
				state.flushPendingFinalIfDue(now, target.SessionID, sink)
			}
		}

		now := time.Now()
		for _, line := range tail.poll() {
			// A line of a voice turn delivered over the Claude channel is spoken on that
			// voice turn's sink and must never be re-voiced as a keyboard turn.
			if a.routeChannelLine(target.ConversationID, line, now) {
				state.reset()
				continue
			}
			if a.IsVoiceTurnActive(target.ConversationID) {
				state.reset()
				continue
			}
			consumeClaudeTranscriptLine(target.SessionID, line, now, state, sink)
		}
	}
}

func consumeClaudeTranscriptLine(
	sessionID string,
	line []byte,
	now time.Time,
	state *claudePassiveTurnState,
	sink core.PassiveTurnEventSink,
) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var entry struct {
		Timestamp  string          `json:"timestamp"`
		SessionID  string          `json:"sessionId"`
		UserType   string          `json:"userType"`
		Meta       bool            `json:"isMeta"`
		Sidechain  bool            `json:"isSidechain"`
		Compact    bool            `json:"isCompactSummary"`
		SourceTool string          `json:"sourceToolAssistantUUID"`
		Origin     json.RawMessage `json:"origin"`
		Type       string          `json:"type"`
		UUID       string          `json:"uuid"`
		Message    struct {
			ID         string          `json:"id"`
			Role       string          `json:"role"`
			StopReason string          `json:"stop_reason"`
			Content    json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &entry) != nil {
		return
	}

	parseContent := func(raw json.RawMessage) (text string, hasToolUse bool, hasToolResult bool) {
		var str string
		if json.Unmarshal(raw, &str) == nil {
			return str, false, false
		}
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &blocks) != nil {
			return "", false, false
		}
		var parts []string
		for _, b := range blocks {
			switch b.Type {
			case "tool_use":
				hasToolUse = true
			case "tool_result":
				hasToolResult = true
			case "text":
				if t := strings.TrimSpace(b.Text); t != "" {
					parts = append(parts, b.Text)
				}
			}
		}
		return strings.Join(parts, "\n"), hasToolUse, hasToolResult
	}

	switch entry.Type {
	case "user":
		txt, hasToolUse, hasToolResult := parseContent(entry.Message.Content)
		if !hasToolResult && !hasToolUse && strings.TrimSpace(txt) != "" {
			state.reset()
			state.ensureTurnID()
			state.userText = strings.TrimSpace(txt)
			// A role alone also describes channel echoes, compaction and command
			// output. Only import unambiguous external input from this live session.
			var atMs int64
			if entry.Timestamp != "" {
				at, err := time.Parse(time.RFC3339Nano, entry.Timestamp)
				if err != nil || at.Before(state.since) {
					return
				}
				atMs = at.UnixMilli()
			}
			if sessionID == "" || entry.SessionID != state.conversationID || entry.UserType != "external" || entry.Message.Role != "user" || entry.Meta || entry.Sidechain || entry.Compact || entry.SourceTool != "" || len(entry.Origin) > 0 || entry.UUID == "" || len(entry.UUID) > 128 {
				return
			}
			for _, prefix := range []string{"<channel", "<command-", "<local-command-", "<task-notification", "<system-reminder", "[Request interrupted"} {
				if strings.HasPrefix(state.userText, prefix) {
					return
				}
			}
			sink(core.PassiveKeyboardEvent{SessionID: sessionID, TurnID: state.turnID, Kind: core.EventOwnerMessage,
				UserMessageID: entry.UUID, AtMs: atMs, UserTranscript: txt})
		}

	case "assistant":
		txt, hasToolUse, _ := parseContent(entry.Message.Content)
		txt = strings.TrimSpace(txt)
		if entry.Message.StopReason == "tool_use" {
			hasToolUse = true
		}
		msgID := entry.Message.ID
		if msgID == "" {
			msgID = entry.UUID
		}

		if hasToolUse {
			progressTxt := txt
			if progressTxt == "" && state.pendingText != "" {
				progressTxt = state.pendingText
			}
			state.pendingText = ""
			state.pendingMsgID = ""
			state.pendingAt = time.Time{}
			if progressTxt == "" {
				return
			}
			tid := state.ensureTurnID()
			pkey := msgID + ":" + progressTxt
			if state.seenProgress[pkey] {
				return
			}
			state.seenProgress[pkey] = true
			sink(core.PassiveKeyboardEvent{
				SessionID:      sessionID,
				TurnID:         tid,
				UserTranscript: state.userText,
				Kind:           core.EventInterTickProgress,
				Text:           progressTxt,
			})
			return
		}

		if txt == "" {
			return
		}

		if entry.Message.StopReason == "end_turn" || entry.Message.StopReason == "stop_sequence" {
			state.pendingText = ""
			state.pendingMsgID = ""
			state.pendingAt = time.Time{}
			tid := state.ensureTurnID()
			ckey := msgID + ":" + txt
			if state.seenCompleted[ckey] {
				return
			}
			state.seenCompleted[ckey] = true
			sink(core.PassiveKeyboardEvent{
				SessionID:      sessionID,
				TurnID:         tid,
				UserTranscript: state.userText,
				Kind:           core.EventAssistantDelta,
				Text:           txt,
			})
			sink(core.PassiveKeyboardEvent{
				SessionID:      sessionID,
				TurnID:         tid,
				UserTranscript: state.userText,
				Kind:           core.EventTurnCompleted,
				Text:           txt,
			})
			state.reset()
			return
		}

		// StopReason is empty/null (intermediate content-block flush): hold briefly to see if tool_use follows.
		state.ensureTurnID()
		state.pendingMsgID = msgID
		state.pendingText = txt
		state.pendingAt = now
	}
}
