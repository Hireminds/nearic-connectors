package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

// AppServerTransport abstracts a bidirectional JSON-RPC stream to Codex App Server.
type AppServerTransport interface {
	io.ReadWriteCloser
}

type boundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.max {
		rem := b.max - b.buf.Len()
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

type stdioProcTransport struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr *boundedBuffer
}

func (p *stdioProcTransport) Read(b []byte) (int, error)  { return p.stdout.Read(b) }
func (p *stdioProcTransport) Write(b []byte) (int, error) { return p.stdin.Write(b) }
func (p *stdioProcTransport) Close() error {
	_ = p.stdin.Close()
	_ = p.stdout.Close()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		_, _ = p.cmd.Process.Wait()
	}
	return nil
}

// SpawnAppServerTransport connects to NEARIC_CODEX_APP_SERVER_URL (unix:// or tcp://) if set,
// or launches `codex app-server --stdio` for local conversations.
func SpawnAppServerTransport(ctx context.Context, codexBinary string, extraArgs ...string) (AppServerTransport, error) {
	if endpoint := strings.TrimSpace(os.Getenv("NEARIC_CODEX_APP_SERVER_URL")); endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil {
			return nil, fmt.Errorf("invalid NEARIC_CODEX_APP_SERVER_URL: %w", err)
		}
		var d net.Dialer
		switch strings.ToLower(u.Scheme) {
		case "unix":
			return d.DialContext(ctx, "unix", u.Path)
		case "tcp":
			return d.DialContext(ctx, "tcp", u.Host)
		default:
			return nil, fmt.Errorf("unsupported NEARIC_CODEX_APP_SERVER_URL scheme %q (expected unix:// or tcp://)", u.Scheme)
		}
	}
	if strings.TrimSpace(codexBinary) == "" {
		codexBinary = "codex"
	}
	args := append([]string{"app-server", "--stdio"}, extraArgs...)
	cmd := exec.CommandContext(ctx, codexBinary, args...)
	stderr := &boundedBuffer{max: 16 * 1024}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	return &stdioProcTransport{cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr}, nil
}

type activeCodexTurn struct {
	voiceTurnID      string
	appTurnID        string
	interruptPending bool
	emit             core.VoiceTurnEventSink
	fullText         strings.Builder
	commentaryItem   map[string]bool
	commentaryBuf    map[string]*strings.Builder
	activeTools      map[string]struct{}
	toolStepCond     *sync.Cond
	doneCh           chan struct{}
}

type queuedCodexTurn struct {
	turn core.InboundVoiceTurn
	emit core.VoiceTurnEventSink
}

// VoiceAdapter connects ConnectorVoiceBridge to existing conversations in Codex App Server.
type VoiceAdapter struct {
	dial       func(ctx context.Context) (AppServerTransport, error)
	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu            sync.Mutex
	transport     AppServerTransport
	writeMu       sync.Mutex
	nextRPCID     atomic.Int64
	pendingRPC    map[int64]chan rpcWireReply
	resumedThread map[string]bool
	activeByConv  map[string]*activeCodexTurn
	queueByConv   map[string][]queuedCodexTurn
	closed        bool

	obsMu     sync.Mutex
	observers map[string]context.CancelFunc
}

type rpcWireReply struct {
	Result json.RawMessage
	Err    error
}

func NewVoiceAdapter(dial func(ctx context.Context) (AppServerTransport, error)) *VoiceAdapter {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &VoiceAdapter{
		dial:          dial,
		baseCtx:       baseCtx,
		baseCancel:    baseCancel,
		pendingRPC:    make(map[int64]chan rpcWireReply),
		resumedThread: make(map[string]bool),
		activeByConv:  make(map[string]*activeCodexTurn),
		queueByConv:   make(map[string][]queuedCodexTurn),
	}
}

func (a *VoiceAdapter) AdapterKind() core.AdapterKind {
	return core.AdapterCodex
}

func (a *VoiceAdapter) Capabilities() []string {
	return []string{
		"steer_mid_turn",
		"queue_turn",
		"interrupt_turn",
		"live_deltas",
		"inter_tick_progress",
	}
}

func (a *VoiceAdapter) Close() error {
	a.mu.Lock()
	a.closed = true
	tr := a.transport
	a.transport = nil
	for _, st := range a.activeByConv {
		st.toolStepCond.Broadcast()
	}
	a.mu.Unlock()
	a.baseCancel()
	a.stopAllObservers()
	if tr != nil {
		return tr.Close()
	}
	return nil
}

func normalizeThreadID(v string) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(v))
	if !threadID.MatchString(norm) {
		return "", false
	}
	return norm, true
}

func (a *VoiceAdapter) ensureConnected(ctx context.Context) error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return errors.New("codex voice adapter closed")
	}
	if a.transport != nil {
		a.mu.Unlock()
		return nil
	}
	baseCtx := a.baseCtx
	a.mu.Unlock()

	tr, err := a.dial(baseCtx)
	if err != nil {
		return err
	}

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		_ = tr.Close()
		return errors.New("codex voice adapter closed")
	}
	if a.transport != nil {
		a.mu.Unlock()
		_ = tr.Close()
		return nil
	}
	a.transport = tr
	a.mu.Unlock()

	go a.readLoop(tr)

	if _, err := a.rpcCall(ctx, "initialize", map[string]any{
		"clientInfo": map[string]any{"name": "nearic_voice_bridge", "version": "1.0.0"},
	}); err != nil {
		a.mu.Lock()
		if a.transport == tr {
			a.transport = nil
		}
		a.mu.Unlock()
		_ = tr.Close()
		return err
	}
	_ = a.writeJSON(map[string]any{"method": "initialized"})
	return nil
}

func (a *VoiceAdapter) ensureThreadResumed(ctx context.Context, rawThreadID string) error {
	normID, ok := normalizeThreadID(rawThreadID)
	if !ok {
		return errors.New("invalid codex threadId")
	}
	if err := a.ensureConnected(ctx); err != nil {
		return err
	}
	a.mu.Lock()
	already := a.resumedThread[normID]
	a.mu.Unlock()
	if already {
		return nil
	}
	if _, err := a.rpcCall(ctx, "thread/resume", map[string]any{
		"threadId":     normID,
		"excludeTurns": true,
	}); err != nil {
		return err
	}
	a.mu.Lock()
	a.resumedThread[normID] = true
	a.mu.Unlock()
	return nil
}

func (a *VoiceAdapter) Prewarm(ctx context.Context, session core.BindingTarget) error {
	return a.ensureThreadResumed(ctx, session.ConversationID)
}

// IsInToolCall reports whether the conversation currently has one or more tool items mid-execution.
func (a *VoiceAdapter) IsInToolCall(rawThreadID string) bool {
	normID, ok := normalizeThreadID(rawThreadID)
	if !ok {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.activeByConv[normID]
	return st != nil && len(st.activeTools) > 0
}

func (a *VoiceAdapter) DeliverTurn(
	ctx context.Context,
	session core.BindingTarget,
	turn core.InboundVoiceTurn,
	emit core.VoiceTurnEventSink,
) (core.VoiceDeliveryStatus, error) {
	convID, ok := normalizeThreadID(session.ConversationID)
	if !ok {
		return core.DeliveryContextMismatch, errors.New("invalid codex conversation UUID")
	}
	if err := a.ensureThreadResumed(ctx, convID); err != nil {
		return core.DeliveryRuntimeOffline, err
	}

	a.mu.Lock()
	running := a.activeByConv[convID]
	if running == nil {
		state := a.newTurnState(turn.TurnID, emit)
		a.activeByConv[convID] = state
		a.mu.Unlock()
		if err := a.startAppTurn(ctx, convID, state, turn); err != nil {
			a.clearTurnState(convID, state)
			return core.DeliveryRuntimeOffline, err
		}
		return core.DeliveryStartedIdle, nil
	}

	switch turn.MidWorkPolicy {
	case core.PolicyQueue:
		a.queueByConv[convID] = append(a.queueByConv[convID], queuedCodexTurn{
			turn: turn,
			emit: emit,
		})
		a.mu.Unlock()
		return core.DeliveryQueued, nil

	case core.PolicyInterrupt:
		prevAppTurnID := running.appTurnID
		if prevAppTurnID == "" {
			running.interruptPending = true
		}
		prevDone := running.doneCh
		a.mu.Unlock()

		if prevAppTurnID != "" {
			_, _ = a.rpcCall(ctx, "turn/interrupt", map[string]any{
				"threadId": convID,
				"turnId":   prevAppTurnID,
			})
		}
		select {
		case <-prevDone:
		case <-ctx.Done():
			return core.DeliveryRuntimeOffline, ctx.Err()
		}

		a.mu.Lock()
		state := a.newTurnState(turn.TurnID, emit)
		a.activeByConv[convID] = state
		a.mu.Unlock()
		if err := a.startAppTurn(ctx, convID, state, turn); err != nil {
			a.clearTurnState(convID, state)
			return core.DeliveryRuntimeOffline, err
		}
		return core.DeliveryInterruptedAndStarted, nil

	default: // PolicySteer: wait for turn initialization and active tool step boundary, then steer!
		stopWake := context.AfterFunc(ctx, func() {
			a.mu.Lock()
			running.toolStepCond.Broadcast()
			a.mu.Unlock()
		})
		for (running.appTurnID == "" || len(running.activeTools) > 0) &&
			a.activeByConv[convID] == running && !a.closed && ctx.Err() == nil {
			running.toolStepCond.Wait()
		}
		stopWake()
		if ctx.Err() != nil {
			a.mu.Unlock()
			return core.DeliveryRuntimeOffline, ctx.Err()
		}
		if a.closed {
			a.mu.Unlock()
			return core.DeliveryRuntimeOffline, errors.New("codex voice adapter closed")
		}
		if a.activeByConv[convID] != running {
			// Active turn completed right at the boundary; start clean turn immediately.
			state := a.newTurnState(turn.TurnID, emit)
			a.activeByConv[convID] = state
			a.mu.Unlock()
			if err := a.startAppTurn(ctx, convID, state, turn); err != nil {
				a.clearTurnState(convID, state)
				return core.DeliveryRuntimeOffline, err
			}
			return core.DeliveryInjectedSteer, nil
		}

		prevVoiceTurnID := running.voiceTurnID
		prevEmit := running.emit
		prevText := running.fullText.String()
		running.voiceTurnID = turn.TurnID
		running.emit = emit
		running.fullText.Reset()
		appTurnID := running.appTurnID
		a.mu.Unlock()

		_, err := a.rpcCall(ctx, "turn/steer", map[string]any{
			"threadId":       convID,
			"expectedTurnId": appTurnID,
			"input": []map[string]any{{
				"type": "text",
				"text": turn.FormatTurnUserText(),
			}},
		})
		if err != nil {
			// If the active turn finished right as turn/steer raced, restore previous sink if still active
			// or start a clean turn when the conversation became idle!
			a.mu.Lock()
			if a.activeByConv[convID] == running {
				running.voiceTurnID = prevVoiceTurnID
				running.emit = prevEmit
				running.fullText.Reset()
				running.fullText.WriteString(prevText)
				a.mu.Unlock()
				return core.DeliveryRuntimeOffline, err
			}
			if a.activeByConv[convID] == nil && !a.closed {
				state := a.newTurnState(turn.TurnID, emit)
				a.activeByConv[convID] = state
				a.mu.Unlock()
				if startErr := a.startAppTurn(ctx, convID, state, turn); startErr != nil {
					a.clearTurnState(convID, state)
					return core.DeliveryRuntimeOffline, startErr
				}
				return core.DeliveryInjectedSteer, nil
			}
			a.mu.Unlock()
			return core.DeliveryRuntimeOffline, err
		}
		return core.DeliveryInjectedSteer, nil
	}
}

func (a *VoiceAdapter) newTurnState(voiceTurnID string, emit core.VoiceTurnEventSink) *activeCodexTurn {
	st := &activeCodexTurn{
		voiceTurnID:    voiceTurnID,
		emit:           emit,
		commentaryItem: make(map[string]bool),
		commentaryBuf:  make(map[string]*strings.Builder),
		activeTools:    make(map[string]struct{}),
		doneCh:         make(chan struct{}),
	}
	st.toolStepCond = sync.NewCond(&a.mu)
	return st
}

func (a *VoiceAdapter) clearTurnState(convID string, st *activeCodexTurn) {
	a.mu.Lock()
	if a.activeByConv[convID] == st {
		delete(a.activeByConv, convID)
	}
	clear(st.activeTools)
	st.toolStepCond.Broadcast()
	select {
	case <-st.doneCh:
	default:
		close(st.doneCh)
	}
	var next *queuedCodexTurn
	if !a.closed {
		if q := a.queueByConv[convID]; len(q) > 0 {
			item := q[0]
			a.queueByConv[convID] = q[1:]
			next = &item
		}
	}
	var nextState *activeCodexTurn
	baseCtx := a.baseCtx
	if next != nil {
		nextState = a.newTurnState(next.turn.TurnID, next.emit)
		a.activeByConv[convID] = nextState
	}
	a.mu.Unlock()

	if next != nil && nextState != nil {
		go func() {
			if err := a.startAppTurn(baseCtx, convID, nextState, next.turn); err != nil {
				next.emit(core.EventTurnFailed, err.Error())
				a.clearTurnState(convID, nextState)
			}
		}()
	}
}

func (a *VoiceAdapter) assignAppTurnID(convID string, st *activeCodexTurn, appTurnID string) {
	if appTurnID == "" {
		return
	}
	shouldInterrupt := false
	a.mu.Lock()
	if st.appTurnID == "" {
		st.appTurnID = appTurnID
		shouldInterrupt = st.interruptPending
		st.toolStepCond.Broadcast()
	}
	baseCtx := a.baseCtx
	a.mu.Unlock()

	if shouldInterrupt {
		go func() {
			_, _ = a.rpcCall(baseCtx, "turn/interrupt", map[string]any{
				"threadId": convID,
				"turnId":   appTurnID,
			})
		}()
	}
}

func (a *VoiceAdapter) startAppTurn(ctx context.Context, convID string, st *activeCodexTurn, turn core.InboundVoiceTurn) error {
	raw, err := a.rpcCall(ctx, "turn/start", map[string]any{
		"threadId": convID,
		"input": []map[string]any{{
			"type": "text",
			"text": turn.FormatTurnUserText(),
		}},
	})
	if err != nil {
		return err
	}
	var resp struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if err := json.Unmarshal(raw, &resp); err == nil && resp.Turn.ID != "" {
		a.assignAppTurnID(convID, st, resp.Turn.ID)
	}
	return nil
}

func (a *VoiceAdapter) writeJSON(v any) error {
	a.mu.Lock()
	tr := a.transport
	a.mu.Unlock()
	if tr == nil {
		return errors.New("codex transport disconnected")
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	_, err = tr.Write(data)
	return err
}

func (a *VoiceAdapter) rpcCall(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := a.nextRPCID.Add(1)
	ch := make(chan rpcWireReply, 1)
	a.mu.Lock()
	a.pendingRPC[id] = ch
	a.mu.Unlock()

	if err := a.writeJSON(map[string]any{
		"id":     id,
		"method": method,
		"params": params,
	}); err != nil {
		a.mu.Lock()
		delete(a.pendingRPC, id)
		a.mu.Unlock()
		return nil, err
	}

	select {
	case <-ctx.Done():
		a.mu.Lock()
		delete(a.pendingRPC, id)
		a.mu.Unlock()
		return nil, ctx.Err()
	case rep := <-ch:
		return rep.Result, rep.Err
	}
}

func (a *VoiceAdapter) readLoop(tr AppServerTransport) {
	scanner := bufio.NewScanner(tr)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var envelope struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(line, &envelope); err != nil {
			continue
		}
		hasID := len(envelope.ID) > 0 && string(envelope.ID) != "null"
		if hasID && envelope.Method == "" {
			var numID int64
			if json.Unmarshal(envelope.ID, &numID) != nil {
				continue
			}
			a.mu.Lock()
			ch, ok := a.pendingRPC[numID]
			if ok {
				delete(a.pendingRPC, numID)
			}
			a.mu.Unlock()
			if ok {
				if envelope.Error != nil {
					ch <- rpcWireReply{Err: fmt.Errorf("rpc %d: %s", envelope.Error.Code, envelope.Error.Message)}
				} else {
					ch <- rpcWireReply{Result: envelope.Result}
				}
			}
			continue
		}
		if hasID && envelope.Method != "" {
			// Server->client JSON-RPC request (e.g. interactive approval/elicitation): respond immediately
			// so Codex App Server never blocks waiting for a headless bridge response.
			_ = a.writeJSON(map[string]any{
				"id": envelope.ID,
				"error": map[string]any{
					"code":    -32601,
					"message": "Interactive approval is not available on headless voice bridge",
				},
			})
			continue
		}
		if envelope.Method != "" {
			a.handleNotification(envelope.Method, envelope.Params)
		}
	}

	var failedSinks []core.VoiceTurnEventSink
	a.mu.Lock()
	if a.transport == tr {
		a.transport = nil
	}
	clear(a.resumedThread)
	for id, ch := range a.pendingRPC {
		delete(a.pendingRPC, id)
		ch <- rpcWireReply{Err: io.ErrUnexpectedEOF}
	}
	for convID, st := range a.activeByConv {
		delete(a.activeByConv, convID)
		clear(st.activeTools)
		st.toolStepCond.Broadcast()
		if st.emit != nil {
			failedSinks = append(failedSinks, st.emit)
		}
		select {
		case <-st.doneCh:
		default:
			close(st.doneCh)
		}
	}
	for convID, q := range a.queueByConv {
		delete(a.queueByConv, convID)
		for _, item := range q {
			if item.emit != nil {
				failedSinks = append(failedSinks, item.emit)
			}
		}
	}
	a.mu.Unlock()

	for _, sink := range failedSinks {
		sink(core.EventTurnFailed, "codex runtime disconnected")
	}
}

func isToolItemType(itemType string) bool {
	switch itemType {
	case "mcpToolCall", "functionCall", "commandExecution", "toolCall", "fileChange":
		return true
	default:
		return false
	}
}

func (a *VoiceAdapter) handleNotification(method string, rawParams json.RawMessage) {
	switch method {
	case "turn/started":
		var p struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if json.Unmarshal(rawParams, &p) != nil {
			return
		}
		convID, ok := normalizeThreadID(p.ThreadID)
		if !ok {
			return
		}
		a.mu.Lock()
		st := a.activeByConv[convID]
		a.mu.Unlock()
		if st != nil && p.Turn.ID != "" {
			a.assignAppTurnID(convID, st, p.Turn.ID)
		}

	case "item/started":
		var p struct {
			ThreadID string `json:"threadId"`
			Item     struct {
				ID    string `json:"id"`
				Type  string `json:"type"`
				Phase string `json:"phase"`
				Text  string `json:"text"`
			} `json:"item"`
		}
		if json.Unmarshal(rawParams, &p) != nil {
			return
		}
		convID, ok := normalizeThreadID(p.ThreadID)
		if !ok {
			return
		}
		a.mu.Lock()
		st := a.activeByConv[convID]
		if st != nil {
			if p.Item.Type == "agentMessage" && p.Item.Phase == "commentary" {
				st.commentaryItem[p.Item.ID] = true
				st.commentaryBuf[p.Item.ID] = &strings.Builder{}
			} else if isToolItemType(p.Item.Type) {
				toolKey := p.Item.ID
				if toolKey == "" {
					toolKey = p.Item.Type
				}
				st.activeTools[toolKey] = struct{}{}
			}
		}
		a.mu.Unlock()

	case "item/agentMessage/delta":
		var p struct {
			ThreadID string `json:"threadId"`
			ItemID   string `json:"itemId"`
			Delta    string `json:"delta"`
			Phase    string `json:"phase"`
		}
		if json.Unmarshal(rawParams, &p) != nil || p.Delta == "" {
			return
		}
		convID, ok := normalizeThreadID(p.ThreadID)
		if !ok {
			return
		}
		var emitFn core.VoiceTurnEventSink
		var emitDelta string
		a.mu.Lock()
		st := a.activeByConv[convID]
		if st != nil {
			if st.commentaryItem[p.ItemID] || p.Phase == "commentary" {
				st.commentaryItem[p.ItemID] = true
				buf := st.commentaryBuf[p.ItemID]
				if buf == nil {
					buf = &strings.Builder{}
					st.commentaryBuf[p.ItemID] = buf
				}
				buf.WriteString(p.Delta)
			} else {
				st.fullText.WriteString(p.Delta)
				emitFn = st.emit
				emitDelta = p.Delta
			}
		}
		a.mu.Unlock()
		if emitFn != nil && emitDelta != "" {
			emitFn(core.EventAssistantDelta, emitDelta)
		}

	case "item/completed":
		var p struct {
			ThreadID string `json:"threadId"`
			Item     struct {
				ID    string `json:"id"`
				Type  string `json:"type"`
				Phase string `json:"phase"`
				Text  string `json:"text"`
			} `json:"item"`
		}
		if json.Unmarshal(rawParams, &p) != nil {
			return
		}
		convID, ok := normalizeThreadID(p.ThreadID)
		if !ok {
			return
		}
		var progressFn core.VoiceTurnEventSink
		var progressText string
		a.mu.Lock()
		st := a.activeByConv[convID]
		if st != nil {
			if st.commentaryItem[p.Item.ID] || (p.Item.Type == "agentMessage" && p.Item.Phase == "commentary") {
				if buf := st.commentaryBuf[p.Item.ID]; buf != nil && buf.Len() > 0 {
					progressText = strings.TrimSpace(buf.String())
				} else {
					progressText = strings.TrimSpace(p.Item.Text)
				}
				delete(st.commentaryBuf, p.Item.ID)
				progressFn = st.emit
			} else if isToolItemType(p.Item.Type) {
				if p.Item.ID != "" {
					delete(st.activeTools, p.Item.ID)
				} else {
					delete(st.activeTools, p.Item.Type)
				}
				if len(st.activeTools) == 0 {
					st.toolStepCond.Broadcast()
				}
			}
		}
		a.mu.Unlock()
		if progressFn != nil && progressText != "" {
			progressFn(core.EventInterTickProgress, progressText)
		}

	case "turn/completed":
		var p struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"turn"`
		}
		if json.Unmarshal(rawParams, &p) != nil {
			return
		}
		convID, ok := normalizeThreadID(p.ThreadID)
		if !ok {
			return
		}
		a.mu.Lock()
		st := a.activeByConv[convID]
		if st == nil || (st.appTurnID != "" && p.Turn.ID != "" && st.appTurnID != p.Turn.ID) {
			a.mu.Unlock()
			return
		}
		emitFn := st.emit
		finalText := st.fullText.String()
		status := p.Turn.Status
		a.mu.Unlock()

		if status == "interrupted" || status == "cancelled" {
			a.clearTurnState(convID, st)
			return
		}
		if status == "failed" {
			emitFn(core.EventTurnFailed, "codex turn failed")
			a.clearTurnState(convID, st)
			return
		}
		emitFn(core.EventTurnCompleted, finalText)
		a.clearTurnState(convID, st)
	}
}
