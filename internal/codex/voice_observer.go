package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

// IsVoiceTurnActive reports whether a voice-initiated turn is currently executing on the conversation.
func (a *VoiceAdapter) IsVoiceTurnActive(rawThreadID string) bool {
	convID, ok := normalizeThreadID(rawThreadID)
	if !ok {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activeByConv[convID] != nil || len(a.queueByConv[convID]) > 0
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
	if closed || sink == nil {
		a.stopAllObservers()
		return
	}

	desired := make(map[string]core.BindingTarget, len(bindings))
	for _, b := range bindings {
		convID, ok := normalizeThreadID(b.ConversationID)
		if !ok || strings.TrimSpace(b.SessionID) == "" {
			continue
		}
		b.ConversationID = convID
		b.SessionID = strings.ToLower(strings.TrimSpace(b.SessionID))
		key := b.SessionID + ":" + convID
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

type codexPassiveTurnState struct {
	turnID        string
	userText      string
	finalText     string
	emittedFinal  bool
	seenItemIDs   map[string]bool
}

func (s *codexPassiveTurnState) reset() {
	s.turnID = ""
	s.userText = ""
	s.finalText = ""
	s.emittedFinal = false
	s.seenItemIDs = make(map[string]bool)
}

func (s *codexPassiveTurnState) ensureTurnID(candidate string) string {
	if s.turnID != "" {
		return s.turnID
	}
	norm := strings.ToLower(strings.TrimSpace(candidate))
	if threadID.MatchString(norm) {
		s.turnID = norm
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

func (a *VoiceAdapter) watchConversationJSONL(
	ctx context.Context,
	target core.BindingTarget,
	sink core.PassiveTurnEventSink,
) {
	path := findCodexTranscriptFile(target.ConversationID)
	var offset int64
	if path != "" {
		if st, err := os.Stat(path); err == nil {
			offset = st.Size()
		}
	}

	var partial bytes.Buffer
	state := &codexPassiveTurnState{seenItemIDs: make(map[string]bool)}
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
				continue
			}
			offset = 0
		}

		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		if st.Size() < offset {
			offset = 0
			partial.Reset()
		}
		if st.Size() == offset {
			continue
		}

		f, err := os.Open(path)
		if err != nil {
			continue
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			continue
		}
		chunk, err := io.ReadAll(io.LimitReader(f, 2*1024*1024))
		_ = f.Close()
		if len(chunk) == 0 && err != nil {
			continue
		}
		offset += int64(len(chunk))
		partial.Write(chunk)

		voiceActive := a.IsVoiceTurnActive(target.ConversationID)
		for {
			raw := partial.Bytes()
			nl := bytes.IndexByte(raw, '\n')
			if nl < 0 {
				break
			}
			line := append([]byte(nil), raw[:nl]...)
			partial.Next(nl + 1)
			if voiceActive {
				state.reset()
				continue
			}
			a.consumeCodexTranscriptLine(target.SessionID, line, state, sink)
		}
	}
}

func (a *VoiceAdapter) consumeCodexTranscriptLine(
	sessionID string,
	line []byte,
	state *codexPassiveTurnState,
	sink core.PassiveTurnEventSink,
) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var entry struct {
		Type    string `json:"type"`
		Payload struct {
			Type             string `json:"type"`
			ID               string `json:"id"`
			TurnID           string `json:"turn_id"`
			Role             string `json:"role"`
			Phase            string `json:"phase"`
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

	switch entry.Type {
	case "event_msg":
		switch entry.Payload.Type {
		case "task_started":
			state.reset()
			state.ensureTurnID(entry.Payload.TurnID)
		case "turn_aborted":
			state.reset()
		case "task_complete":
			finalText := strings.TrimSpace(state.finalText)
			if finalText == "" {
				finalText = strings.TrimSpace(entry.Payload.LastAgentMessage)
			}
			if finalText == "" {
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
			if txt != "" {
				if state.emittedFinal {
					state.reset()
				}
				state.ensureTurnID("")
				state.userText = txt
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
