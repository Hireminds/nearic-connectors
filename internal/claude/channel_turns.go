package claude

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

const (
	channelSeenLimit      = 4096
	channelPendingMax     = 10 * time.Minute
	channelActiveStall    = 10 * time.Minute
	channelBusyStale      = 10 * time.Minute
	channelWatcherLinger  = 30 * time.Second
	channelTailScanBytes  = 256 << 10
	channelInterruptedMsg = "[Request interrupted"
)

// channelTurn is a voice turn pushed into a live Claude Code session. It is pending
// until the session JSONL shows the delivered message and active until Claude ends
// the turn; its JSONL output is emitted on the voice turn's own sink.
type channelTurn struct {
	turnID   string
	content  string
	session  core.BindingTarget
	turn     core.InboundVoiceTurn
	emit     core.VoiceTurnEventSink
	endpoint string
	pushedAt time.Time
	lastAt   time.Time
	state    *claudePassiveTurnState
}

// channelConv tracks channel delivery for one Claude conversation. routeMu serializes
// JSONL routing and sink emission across the voice and passive watchers; mu guards state.
type channelConv struct {
	convID  string
	routeMu sync.Mutex

	mu         sync.Mutex
	pending    []*channelTurn
	active     *channelTurn
	busy       bool
	lastLineAt time.Time
	deaf       map[string]bool
	seen       map[string]bool
	seenOrder  []string
	watching   bool
	idleSince  time.Time
}

func newChannelConv(convID string) *channelConv {
	return &channelConv{convID: convID, deaf: make(map[string]bool), seen: make(map[string]bool)}
}

func (c *channelConv) isActive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active != nil
}

func (c *channelConv) busyLocked(now time.Time) bool {
	if c.active != nil || len(c.pending) > 0 {
		return true
	}
	return c.busy && (c.lastLineAt.IsZero() || now.Sub(c.lastLineAt) < channelBusyStale)
}

func (c *channelConv) removePending(t *channelTurn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, p := range c.pending {
		if p == t {
			c.pending = append(c.pending[:i], c.pending[i+1:]...)
			return
		}
	}
}

func (c *channelConv) remember(key string, consumed bool) {
	if _, ok := c.seen[key]; ok {
		return
	}
	c.seen[key] = consumed
	c.seenOrder = append(c.seenOrder, key)
	if len(c.seenOrder) > channelSeenLimit {
		drop := c.seenOrder[0]
		c.seenOrder = c.seenOrder[1:]
		delete(c.seen, drop)
	}
}

type transcriptEntry struct {
	Type    string `json:"type"`
	UUID    string `json:"uuid"`
	Message struct {
		StopReason string          `json:"stop_reason"`
		Content    json.RawMessage `json:"content"`
	} `json:"message"`
}

func transcriptLineKey(entry transcriptEntry, line []byte) string {
	if entry.UUID != "" {
		return "u:" + entry.UUID
	}
	sum := sha256.Sum256(line)
	return "h:" + hex.EncodeToString(sum[:12])
}

// userEntryText returns the typed text of a user entry and whether it carries tool results.
func userEntryText(raw json.RawMessage) (string, bool) {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return strings.TrimSpace(str), false
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return "", false
	}
	var parts []string
	hasToolResult := false
	for _, b := range blocks {
		switch b.Type {
		case "tool_result":
			hasToolResult = true
		case "text":
			if t := strings.TrimSpace(b.Text); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, "\n"), hasToolResult
}

// containsString walks every string in a decoded JSON value, independent of how Claude
// Code stores the delivered channel message.
func containsString(v any, needle string) bool {
	switch x := v.(type) {
	case string:
		return strings.Contains(x, needle)
	case []any:
		for _, item := range x {
			if containsString(item, needle) {
				return true
			}
		}
	case map[string]any:
		for _, item := range x {
			if containsString(item, needle) {
				return true
			}
		}
	}
	return false
}

func (t *channelTurn) matches(line []byte, decoded any) bool {
	if bytes.Contains(line, []byte(t.turnID)) {
		return true
	}
	return t.content != "" && containsString(decoded, t.content)
}

// route processes one JSONL line exactly once per conversation and reports whether it
// belongs to a channel voice turn (so passive keyboard observation must skip it).
func (c *channelConv) route(line []byte, now time.Time) bool {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return false
	}
	var entry transcriptEntry
	if json.Unmarshal(line, &entry) != nil {
		return false
	}
	key := transcriptLineKey(entry, line)

	c.routeMu.Lock()
	defer c.routeMu.Unlock()
	c.mu.Lock()
	if consumed, ok := c.seen[key]; ok {
		c.mu.Unlock()
		return consumed
	}
	var emits []func()
	consumed := c.processLocked(entry, line, now, &emits)
	c.remember(key, consumed)
	c.mu.Unlock()
	for _, fn := range emits {
		fn()
	}
	return consumed
}

func (c *channelConv) sinkFor(t *channelTurn, emits *[]func(), completed *bool) core.PassiveTurnEventSink {
	return func(ev core.PassiveKeyboardEvent) {
		kind, text, emit := ev.Kind, ev.Text, t.emit
		if kind == core.EventTurnCompleted {
			*completed = true
		}
		if emit != nil {
			*emits = append(*emits, func() { emit(kind, text) })
		}
	}
}

func (c *channelConv) processLocked(entry transcriptEntry, line []byte, now time.Time, emits *[]func()) bool {
	c.lastLineAt = now
	if entry.Type == "assistant" {
		stop := entry.Message.StopReason
		if c.active == nil {
			switch stop {
			case "end_turn", "stop_sequence":
				c.busy = false
			case "tool_use":
				c.busy = true
			}
			return false
		}
		t := c.active
		t.lastAt = now
		completed := false
		consumeClaudeTranscriptLine("", line, now, t.state, c.sinkFor(t, emits, &completed))
		if completed {
			c.active = nil
			c.busy = false
		}
		return true
	}

	if len(c.pending) > 0 {
		var decoded any
		_ = json.Unmarshal(line, &decoded)
		for i, p := range c.pending {
			if !p.matches(line, decoded) {
				continue
			}
			c.pending = append(c.pending[:i], c.pending[i+1:]...)
			if prev := c.active; prev != nil && prev.emit != nil {
				emit := prev.emit
				*emits = append(*emits, func() { emit(core.EventTurnFailed, "superseded by a newer voice turn") })
			}
			p.state = &claudePassiveTurnState{}
			p.state.reset()
			p.state.ensureTurnID()
			p.state.userText = p.content
			p.lastAt = now
			c.active = p
			c.busy = true
			return true
		}
	}

	if entry.Type != "user" {
		return c.active != nil
	}
	text, hasToolResult := userEntryText(entry.Message.Content)
	interrupted := strings.HasPrefix(text, channelInterruptedMsg)
	if c.active != nil {
		c.active.lastAt = now
		if interrupted {
			if emit := c.active.emit; emit != nil {
				*emits = append(*emits, func() { emit(core.EventTurnFailed, "claude turn interrupted") })
			}
			c.active = nil
			c.busy = false
		}
		return true
	}
	if !hasToolResult && text != "" {
		c.busy = !interrupted
	}
	return false
}

type channelFallback struct {
	turn *channelTurn
}

// tick flushes held final text of the active turn and resolves pending turns that the
// session never showed: when the session is idle the endpoint is marked deaf (Claude Code
// was not started with the channel enabled) and the turn falls back to `--resume`.
func (c *channelConv) tick(now time.Time, confirmWindow time.Duration) (fallbacks []channelFallback, idle bool) {
	c.routeMu.Lock()
	defer c.routeMu.Unlock()
	var emits []func()
	c.mu.Lock()
	if t := c.active; t != nil {
		completed := false
		t.state.flushPendingFinalIfDue(now, "", c.sinkFor(t, &emits, &completed))
		if completed {
			c.active = nil
			c.busy = false
		} else if now.Sub(t.lastAt) > channelActiveStall {
			if emit := t.emit; emit != nil {
				emits = append(emits, func() { emit(core.EventTurnFailed, "claude turn stalled") })
			}
			c.active = nil
		}
	}
	sessionBusy := c.active != nil || (c.busy && (c.lastLineAt.IsZero() || now.Sub(c.lastLineAt) < channelBusyStale))
	kept := c.pending[:0]
	for _, p := range c.pending {
		age := now.Sub(p.pushedAt)
		switch {
		case age > confirmWindow && !sessionBusy:
			if p.endpoint != "" {
				c.deaf[p.endpoint] = true
			}
			fallbacks = append(fallbacks, channelFallback{turn: p})
		case age > channelPendingMax:
			if emit := p.emit; emit != nil {
				emits = append(emits, func() { emit(core.EventTurnFailed, "claude channel delivery timed out") })
			}
		default:
			kept = append(kept, p)
		}
	}
	for i := len(kept); i < len(c.pending); i++ {
		c.pending[i] = nil
	}
	c.pending = kept
	idle = c.active == nil && len(c.pending) == 0
	if !idle {
		c.idleSince = time.Time{}
	} else if c.idleSince.IsZero() {
		c.idleSince = now
	}
	c.mu.Unlock()
	for _, fn := range emits {
		fn()
	}
	return fallbacks, idle
}

func (c *channelConv) failAll(reason string) {
	c.routeMu.Lock()
	defer c.routeMu.Unlock()
	c.mu.Lock()
	var sinks []core.VoiceTurnEventSink
	if c.active != nil && c.active.emit != nil {
		sinks = append(sinks, c.active.emit)
	}
	for _, p := range c.pending {
		if p.emit != nil {
			sinks = append(sinks, p.emit)
		}
	}
	c.active, c.pending = nil, nil
	c.mu.Unlock()
	for _, sink := range sinks {
		sink(core.EventTurnFailed, reason)
	}
}

// transcriptTailBusy estimates from the end of the session JSONL whether Claude is in
// the middle of a turn when the voice watcher starts.
func transcriptTailBusy(path string, now time.Time) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || now.Sub(st.ModTime()) > 2*time.Minute {
		return false
	}
	start := st.Size() - channelTailScanBytes
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(f, channelTailScanBytes))
	if err != nil {
		return false
	}
	lines := bytes.Split(raw, []byte{'\n'})
	if start > 0 && len(lines) > 0 {
		lines = lines[1:]
	}
	busy := false
	for _, line := range lines {
		var entry transcriptEntry
		if json.Unmarshal(bytes.TrimSpace(line), &entry) != nil {
			continue
		}
		switch entry.Type {
		case "assistant":
			switch entry.Message.StopReason {
			case "end_turn", "stop_sequence":
				busy = false
			case "tool_use":
				busy = true
			}
		case "user":
			text, hasToolResult := userEntryText(entry.Message.Content)
			if !hasToolResult && text != "" {
				busy = !strings.HasPrefix(text, channelInterruptedMsg)
			}
		}
	}
	return busy
}

// jsonlTail incrementally reads complete lines appended to a Claude session JSONL.
type jsonlTail struct {
	convID  string
	path    string
	offset  int64
	partial bytes.Buffer
}

func newJSONLTail(convID string) *jsonlTail {
	t := &jsonlTail{convID: convID, path: findClaudeTranscriptFile(convID)}
	if t.path != "" {
		if st, err := os.Stat(t.path); err == nil {
			t.offset = st.Size()
		}
	}
	return t
}

func (t *jsonlTail) poll() [][]byte {
	if t.path == "" {
		t.path = findClaudeTranscriptFile(t.convID)
		if t.path == "" {
			return nil
		}
		t.offset = 0
	}
	st, err := os.Stat(t.path)
	if err != nil {
		return nil
	}
	if st.Size() < t.offset {
		t.offset = 0
		t.partial.Reset()
	}
	if st.Size() == t.offset {
		return nil
	}
	f, err := os.Open(t.path)
	if err != nil {
		return nil
	}
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		_ = f.Close()
		return nil
	}
	chunk, err := io.ReadAll(io.LimitReader(f, 2*1024*1024))
	_ = f.Close()
	if len(chunk) == 0 && err != nil {
		return nil
	}
	t.offset += int64(len(chunk))
	t.partial.Write(chunk)
	var lines [][]byte
	for {
		raw := t.partial.Bytes()
		nl := bytes.IndexByte(raw, '\n')
		if nl < 0 {
			break
		}
		lines = append(lines, append([]byte(nil), raw[:nl]...))
		t.partial.Next(nl + 1)
	}
	return lines
}
