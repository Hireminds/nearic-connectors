package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

type stdioProcTransport struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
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

// SpawnAppServerTransport launches `codex app-server --stdio` for local conversations.
func SpawnAppServerTransport(ctx context.Context, codexBinary string, extraArgs ...string) (AppServerTransport, error) {
	if strings.TrimSpace(codexBinary) == "" {
		codexBinary = "codex"
	}
	args := append([]string{"app-server", "--stdio"}, extraArgs...)
	cmd := exec.CommandContext(ctx, codexBinary, args...)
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
	return &stdioProcTransport{cmd: cmd, stdin: stdin, stdout: stdout}, nil
}

type activeCodexTurn struct {
	voiceTurnID    string
	appTurnID      string
	emit           core.VoiceTurnEventSink
	fullText       strings.Builder
	commentaryItem map[string]bool
	commentaryBuf  map[string]*strings.Builder
	inToolCall     bool
	toolStepCond   *sync.Cond
	doneCh         chan struct{}
}

type queuedCodexTurn struct {
	ctx  context.Context
	turn core.InboundVoiceTurn
	emit core.VoiceTurnEventSink
}

// VoiceAdapter connects ConnectorVoiceBridge to existing conversations in Codex App Server.
type VoiceAdapter struct {
	dial func(ctx context.Context) (AppServerTransport, error)

	mu            sync.Mutex
	transport     AppServerTransport
	writeMu       sync.Mutex
	nextRPCID     atomic.Int64
	pendingRPC    map[int64]chan rpcWireReply
	resumedThread map[string]bool
	activeByConv  map[string]*activeCodexTurn
	queueByConv   map[string][]queuedCodexTurn
	closed        bool
}

type rpcWireReply struct {
	Result json.RawMessage
	Err    error
}

func NewVoiceAdapter(dial func(ctx context.Context) (AppServerTransport, error)) *VoiceAdapter {
	return &VoiceAdapter{
		dial:          dial,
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
	a.mu.Unlock()
	if tr != nil {
		return tr.Close()
	}
	return nil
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
	a.mu.Unlock()

	tr, err := a.dial(ctx)
	if err != nil {
		return err
	}

	a.mu.Lock()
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
		_ = tr.Close()
		return err
	}
	_ = a.writeJSON(map[string]any{"method": "initialized"})
	return nil
}

func (a *VoiceAdapter) ensureThreadResumed(ctx context.Context, threadID string) error {
	if !threadIDPattern(threadID) {
		return errors.New("invalid codex threadId")
	}
	if err := a.ensureConnected(ctx); err != nil {
		return err
	}
	a.mu.Lock()
	already := a.resumedThread[threadID]
	a.mu.Unlock()
	if already {
		return nil
	}
	if _, err := a.rpcCall(ctx, "thread/resume", map[string]any{
		"threadId":     threadID,
		"excludeTurns": true,
	}); err != nil {
		return err
	}
	a.mu.Lock()
	a.resumedThread[threadID] = true
	a.mu.Unlock()
	return nil
}

func threadIDPattern(v string) bool {
	return threadID.MatchString(strings.ToLower(strings.TrimSpace(v)))
}

func (a *VoiceAdapter) Prewarm(ctx context.Context, session core.BindingTarget) error {
	return a.ensureThreadResumed(ctx, session.ConversationID)
}

// IsInToolCall reports whether the conversation currently has a tool item mid-execution.
func (a *VoiceAdapter) IsInToolCall(threadID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.activeByConv[strings.TrimSpace(threadID)]
	return st != nil && st.inToolCall
}

func (a *VoiceAdapter) DeliverTurn(
	ctx context.Context,
	session core.BindingTarget,
	turn core.InboundVoiceTurn,
	emit core.VoiceTurnEventSink,
) (core.VoiceDeliveryStatus, error) {
	convID := strings.TrimSpace(session.ConversationID)
	if !threadIDPattern(convID) {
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
			ctx:  context.WithoutCancel(ctx),
			turn: turn,
			emit: emit,
		})
		a.mu.Unlock()
		return core.DeliveryQueued, nil

	case core.PolicyInterrupt:
		prevAppTurnID := running.appTurnID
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
		for (running.appTurnID == "" || running.inToolCall) && a.activeByConv[convID] == running {
			running.toolStepCond.Wait()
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
		// Switch the active turn's event sink & voiceTurnID to the steered turn so subsequent ticks stream to it.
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
	st.inToolCall = false
	st.toolStepCond.Broadcast()
	select {
	case <-st.doneCh:
	default:
		close(st.doneCh)
	}
	var next *queuedCodexTurn
	if q := a.queueByConv[convID]; len(q) > 0 {
		item := q[0]
		a.queueByConv[convID] = q[1:]
		next = &item
	}
	var nextState *activeCodexTurn
	if next != nil {
		nextState = a.newTurnState(next.turn.TurnID, next.emit)
		a.activeByConv[convID] = nextState
	}
	a.mu.Unlock()

	if next != nil && nextState != nil {
		go func() {
			if err := a.startAppTurn(next.ctx, convID, nextState, next.turn); err != nil {
				next.emit(core.EventTurnFailed, err.Error())
				a.clearTurnState(convID, nextState)
			}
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
		a.mu.Lock()
		st.appTurnID = resp.Turn.ID
		st.toolStepCond.Broadcast()
		a.mu.Unlock()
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
			ID     *int64          `json:"id"`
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
		if envelope.ID != nil && envelope.Method == "" {
			a.mu.Lock()
			ch, ok := a.pendingRPC[*envelope.ID]
			if ok {
				delete(a.pendingRPC, *envelope.ID)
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
		if envelope.Method != "" {
			a.handleNotification(envelope.Method, envelope.Params)
		}
	}

	a.mu.Lock()
	if a.transport == tr {
		a.transport = nil
	}
	for id, ch := range a.pendingRPC {
		delete(a.pendingRPC, id)
		ch <- rpcWireReply{Err: io.ErrUnexpectedEOF}
	}
	for convID, st := range a.activeByConv {
		delete(a.activeByConv, convID)
		st.inToolCall = false
		st.toolStepCond.Broadcast()
		select {
		case <-st.doneCh:
		default:
			close(st.doneCh)
		}
	}
	a.mu.Unlock()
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
		a.mu.Lock()
		st := a.activeByConv[p.ThreadID]
		if st != nil {
			if p.Item.Type == "agentMessage" && p.Item.Phase == "commentary" {
				st.commentaryItem[p.Item.ID] = true
				st.commentaryBuf[p.Item.ID] = &strings.Builder{}
			} else if isToolItemType(p.Item.Type) {
				st.inToolCall = true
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
		var emitFn core.VoiceTurnEventSink
		var emitDelta string
		a.mu.Lock()
		st := a.activeByConv[p.ThreadID]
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
		var progressFn core.VoiceTurnEventSink
		var progressText string
		a.mu.Lock()
		st := a.activeByConv[p.ThreadID]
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
				st.inToolCall = false
				st.toolStepCond.Broadcast()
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
		a.mu.Lock()
		st := a.activeByConv[p.ThreadID]
		if st == nil || (st.appTurnID != "" && p.Turn.ID != "" && st.appTurnID != p.Turn.ID) {
			a.mu.Unlock()
			return
		}
		emitFn := st.emit
		finalText := st.fullText.String()
		status := p.Turn.Status
		a.mu.Unlock()

		if status == "interrupted" || status == "cancelled" {
			a.clearTurnState(p.ThreadID, st)
			return
		}
		if status == "failed" {
			emitFn(core.EventTurnFailed, "codex turn failed")
			a.clearTurnState(p.ThreadID, st)
			return
		}
		emitFn(core.EventTurnCompleted, finalText)
		a.clearTurnState(p.ThreadID, st)
	}
}
