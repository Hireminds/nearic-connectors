package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

var claudeUUID = regexp.MustCompile(`^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$`)

// StreamProcess abstracts a bidirectional Claude Code `stream-json` stdio session.
type StreamProcess interface {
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

type execClaudeProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr *boundedBuffer
}

func (p *execClaudeProcess) Pid() int {
	if p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

func (p *execClaudeProcess) Read(b []byte) (int, error)  { return p.stdout.Read(b) }
func (p *execClaudeProcess) Write(b []byte) (int, error) { return p.stdin.Write(b) }
func (p *execClaudeProcess) Close() error {
	_ = p.stdin.Close()
	_ = p.stdout.Close()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		_, _ = p.cmd.Process.Wait()
	}
	return nil
}

// SpawnClaudeStreamProcess starts `claude --print --input-format stream-json --output-format stream-json --include-partial-messages --verbose --resume <sessionID>`.
func SpawnClaudeStreamProcess(ctx context.Context, claudeBin, conversationID string, extraArgs ...string) (StreamProcess, error) {
	return SpawnClaudeStreamProcessInDir(ctx, claudeBin, conversationID, "", extraArgs...)
}

// SpawnClaudeStreamProcessInDir launches Claude Code inside the resolved conversation project directory so `--resume` finds its session store.
// It is the fallback for conversations without a live interactive session on the Claude channel.
func SpawnClaudeStreamProcessInDir(ctx context.Context, claudeBin, conversationID, projectDir string, extraArgs ...string) (StreamProcess, error) {
	claudeBin = ResolveClaudeExecutable(claudeBin)
	args := []string{
		"--print",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--include-partial-messages",
		"--verbose",
		"--resume", conversationID,
	}
	args = append(args, extraArgs...)
	cmd := exec.CommandContext(ctx, claudeBin, args...)
	// The headless worker loads the Nearic plugin too; its `nearic mcp` must not claim the
	// conversation's channel, which belongs to the interactive session.
	cmd.Env = append(claudeChildEnv(claudeBin), channelDisableEnv+"=off")
	if dir := strings.TrimSpace(projectDir); dir != "" {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			cmd.Dir = dir
		}
	}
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
	return &execClaudeProcess{cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr}, nil
}

type queuedClaudeTurn struct {
	turn core.InboundVoiceTurn
	emit core.VoiceTurnEventSink
}

const (
	defaultClaudeSteerToolWait = 800 * time.Millisecond
	defaultClaudeInterruptWait = 10 * time.Second
)

type claudeSessionWorker struct {
	convID        string
	proc          StreamProcess
	steerToolWait time.Duration
	interruptWait time.Duration
	writeMu       sync.Mutex

	mu            sync.Mutex
	busy          bool
	activeTools   int
	inThinking    bool
	toolCond      *sync.Cond
	idleCond      *sync.Cond
	activeEmit    core.VoiceTurnEventSink
	tickText      strings.Builder
	msgText       strings.Builder
	fullText      strings.Builder
	sawCommentary bool
	emittedText   bool
	queue         []queuedClaudeTurn
	closed        bool
}

// VoiceAdapter delivers voice turns into existing Claude Code sessions via bidirectional stream-json.
type VoiceAdapter struct {
	spawn      func(ctx context.Context, conversationID, projectDir string) (StreamProcess, error)
	baseCtx    context.Context
	baseCancel context.CancelFunc
	mu         sync.Mutex
	workers    map[string]*claudeSessionWorker
	closed     bool

	obsMu     sync.Mutex
	observers map[string]context.CancelFunc

	// Live interactive sessions receive turns over the Claude channel of their `nearic mcp`.
	channelDir      string
	channelDisabled bool
	channelTimeout  time.Duration
	confirmWindow   time.Duration
	steerToolWait   time.Duration
	interruptWait   time.Duration
	chMu            sync.Mutex
	chConvs         map[string]*channelConv
}

func NewVoiceAdapter(spawn func(ctx context.Context, conversationID string) (StreamProcess, error)) *VoiceAdapter {
	return NewVoiceAdapterWithDir(func(ctx context.Context, conversationID, _ string) (StreamProcess, error) {
		return spawn(ctx, conversationID)
	})
}

func NewVoiceAdapterWithDir(spawn func(ctx context.Context, conversationID, projectDir string) (StreamProcess, error)) *VoiceAdapter {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &VoiceAdapter{
		spawn:          spawn,
		baseCtx:        baseCtx,
		baseCancel:     baseCancel,
		workers:        make(map[string]*claudeSessionWorker),
		channelTimeout: defaultChannelTimeout,
		confirmWindow:  defaultConfirmWindow,
		steerToolWait:  defaultClaudeSteerToolWait,
		interruptWait:  defaultClaudeInterruptWait,
		chConvs:        make(map[string]*channelConv),
	}
}

func (a *VoiceAdapter) AdapterKind() core.AdapterKind {
	return core.AdapterClaudeCode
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
	list := make([]*claudeSessionWorker, 0, len(a.workers))
	for k, w := range a.workers {
		delete(a.workers, k)
		list = append(list, w)
	}
	a.mu.Unlock()
	a.baseCancel()
	a.stopAllObservers()
	a.failChannelTurns()
	for _, w := range list {
		_ = w.proc.Close()
	}
	return nil
}

func (a *VoiceAdapter) ensureWorker(_ context.Context, convID, projectDir string) (*claudeSessionWorker, error) {
	norm := strings.ToLower(strings.TrimSpace(convID))
	if !claudeUUID.MatchString(norm) {
		return nil, errors.New("invalid claude conversation UUID")
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil, errors.New("claude voice adapter closed")
	}
	existing := a.workers[norm]
	baseCtx := a.baseCtx
	a.mu.Unlock()
	if existing != nil && !existing.isClosed() {
		return existing, nil
	}

	proc, err := a.spawn(baseCtx, norm, projectDir)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	steerWait := a.steerToolWait
	intWait := a.interruptWait
	a.mu.Unlock()
	w := &claudeSessionWorker{
		convID:        norm,
		proc:          proc,
		steerToolWait: steerWait,
		interruptWait: intWait,
	}
	w.toolCond = sync.NewCond(&w.mu)
	w.idleCond = sync.NewCond(&w.mu)

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		_ = proc.Close()
		return nil, errors.New("claude voice adapter closed")
	}
	if cur := a.workers[norm]; cur != nil && !cur.isClosed() {
		a.mu.Unlock()
		_ = proc.Close()
		return cur, nil
	}
	a.workers[norm] = w
	a.mu.Unlock()

	go w.readLoop()
	return w, nil
}

func (a *VoiceAdapter) Prewarm(ctx context.Context, session core.BindingTarget) error {
	// An open interactive session takes turns over its channel; a headless worker would
	// only compete with it.
	if a.HasLiveChannel(session.ConversationID) {
		return nil
	}
	_, err := a.ensureWorker(ctx, session.ConversationID, session.ProjectDir)
	return err
}

func (a *VoiceAdapter) DeliverTurn(
	ctx context.Context,
	session core.BindingTarget,
	turn core.InboundVoiceTurn,
	emit core.VoiceTurnEventSink,
) (core.VoiceDeliveryStatus, error) {
	norm := strings.ToLower(strings.TrimSpace(session.ConversationID))
	if !claudeUUID.MatchString(norm) {
		return core.DeliveryContextMismatch, errors.New("invalid claude conversation UUID")
	}
	// Path A: the conversation is open in an interactive Claude Code session.
	if status, ok := a.deliverViaChannel(session, norm, turn, emit); ok {
		return status, nil
	}
	// Path B: closed or headless conversation through `claude --print --resume`.
	return a.deliverViaWorker(ctx, session, norm, turn, emit)
}

func (a *VoiceAdapter) deliverViaWorker(
	ctx context.Context,
	session core.BindingTarget,
	norm string,
	turn core.InboundVoiceTurn,
	emit core.VoiceTurnEventSink,
) (core.VoiceDeliveryStatus, error) {
	w, err := a.ensureWorker(ctx, norm, session.ProjectDir)
	if err != nil {
		return core.DeliveryRuntimeOffline, err
	}
	return w.deliver(ctx, turn, emit)
}

func (w *claudeSessionWorker) pid() int {
	if p, ok := w.proc.(interface{ Pid() int }); ok {
		return p.Pid()
	}
	return 0
}

func (w *claudeSessionWorker) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

func (w *claudeSessionWorker) resetTurnBuffersLocked(emit core.VoiceTurnEventSink) {
	w.activeEmit = emit
	w.tickText.Reset()
	w.msgText.Reset()
	w.fullText.Reset()
	w.sawCommentary = false
	w.emittedText = false
	w.inThinking = false
}

func (w *claudeSessionWorker) writeLineJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	_, err = w.proc.Write(raw)
	return err
}

func (w *claudeSessionWorker) sendUserFrame(turn core.InboundVoiceTurn) error {
	return w.writeLineJSON(map[string]any{
		"type":       "user",
		"session_id": w.convID,
		"message": map[string]any{
			"role":    "user",
			"content": turn.FormatTurnUserText(),
		},
	})
}

func (w *claudeSessionWorker) deliver(
	ctx context.Context,
	turn core.InboundVoiceTurn,
	emit core.VoiceTurnEventSink,
) (core.VoiceDeliveryStatus, error) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return core.DeliveryRuntimeOffline, io.ErrClosedPipe
	}
	if !w.busy {
		w.busy = true
		w.resetTurnBuffersLocked(emit)
		w.mu.Unlock()

		if err := w.sendUserFrame(turn); err != nil {
			w.mu.Lock()
			w.busy = false
			w.activeEmit = nil
			w.idleCond.Broadcast()
			w.mu.Unlock()
			return core.DeliveryRuntimeOffline, err
		}
		return core.DeliveryStartedIdle, nil
	}

	switch turn.MidWorkPolicy {
	case core.PolicyQueue:
		w.queue = append(w.queue, queuedClaudeTurn{turn: turn, emit: emit})
		w.mu.Unlock()
		return core.DeliveryQueued, nil

	case core.PolicyInterrupt:
		w.mu.Unlock()
		_ = w.writeLineJSON(map[string]any{
			"type":       "control_request",
			"request_id": "interrupt_" + turn.TurnID,
			"request": map[string]any{
				"subtype": "interrupt",
			},
		})
		intDur := w.interruptWait
		if intDur <= 0 {
			intDur = defaultClaudeInterruptWait
		}
		intDeadline := time.Now().Add(intDur)
		intTimer := time.AfterFunc(intDur, func() {
			w.mu.Lock()
			w.idleCond.Broadcast()
			w.mu.Unlock()
		})
		stopIdleWake := context.AfterFunc(ctx, func() {
			w.mu.Lock()
			w.idleCond.Broadcast()
			w.mu.Unlock()
		})
		w.mu.Lock()
		for w.busy && !w.closed && ctx.Err() == nil {
			if !time.Now().Before(intDeadline) {
				break
			}
			w.idleCond.Wait()
		}
		intTimer.Stop()
		stopIdleWake()
		if ctx.Err() != nil {
			w.mu.Unlock()
			return core.DeliveryRuntimeOffline, ctx.Err()
		}
		if w.closed {
			w.mu.Unlock()
			return core.DeliveryRuntimeOffline, io.ErrClosedPipe
		}
		if w.busy {
			w.queue = append(w.queue, queuedClaudeTurn{turn: turn, emit: emit})
			w.mu.Unlock()
			return core.DeliveryQueued, nil
		}

		w.busy = true
		w.resetTurnBuffersLocked(emit)
		w.mu.Unlock()

		if err := w.sendUserFrame(turn); err != nil {
			w.mu.Lock()
			w.busy = false
			w.activeEmit = nil
			w.idleCond.Broadcast()
			w.mu.Unlock()
			return core.DeliveryRuntimeOffline, err
		}
		return core.DeliveryInterruptedAndStarted, nil

	default: // PolicySteer: wait up to steerToolWait for active tool steps to complete, otherwise queue without blocking ACK.
		waitDur := w.steerToolWait
		if waitDur <= 0 {
			waitDur = defaultClaudeSteerToolWait
		}
		deadline := time.Now().Add(waitDur)
		wakeTimer := time.AfterFunc(waitDur, func() {
			w.mu.Lock()
			w.toolCond.Broadcast()
			w.mu.Unlock()
		})
		stopToolWake := context.AfterFunc(ctx, func() {
			w.mu.Lock()
			w.toolCond.Broadcast()
			w.mu.Unlock()
		})
		for w.activeTools > 0 && w.busy && !w.closed && ctx.Err() == nil {
			if !time.Now().Before(deadline) {
				break
			}
			w.toolCond.Wait()
		}
		wakeTimer.Stop()
		stopToolWake()
		if ctx.Err() != nil {
			w.mu.Unlock()
			return core.DeliveryRuntimeOffline, ctx.Err()
		}
		if w.closed {
			w.mu.Unlock()
			return core.DeliveryRuntimeOffline, io.ErrClosedPipe
		}
		if w.activeTools > 0 && w.busy {
			w.queue = append(w.queue, queuedClaudeTurn{turn: turn, emit: emit})
			w.mu.Unlock()
			return core.DeliveryQueued, nil
		}
		w.busy = true
		w.resetTurnBuffersLocked(emit)
		w.mu.Unlock()

		if err := w.sendUserFrame(turn); err != nil {
			w.mu.Lock()
			w.busy = false
			w.activeEmit = nil
			w.idleCond.Broadcast()
			w.mu.Unlock()
			return core.DeliveryRuntimeOffline, err
		}
		return core.DeliveryInjectedSteer, nil
	}
}

func (w *claudeSessionWorker) readLoop() {
	scanner := bufio.NewScanner(w.proc)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var frame struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			IsError bool   `json:"is_error"`
			Result  string `json:"result"`
			Event   struct {
				Type         string `json:"type"`
				ContentBlock struct {
					ID    string `json:"id"`
					Type  string `json:"type"`
					Name  string `json:"name"`
					Phase string `json:"phase"`
				} `json:"content_block"`
				Delta struct {
					Type       string `json:"type"`
					Text       string `json:"text"`
					StopReason string `json:"stop_reason"`
				} `json:"delta"`
			} `json:"event"`
			Message struct {
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &frame) != nil {
			continue
		}

		switch frame.Type {
		case "stream_event":
			switch frame.Event.Type {
			case "message_start":
				w.mu.Lock()
				w.tickText.Reset()
				w.msgText.Reset()
				w.sawCommentary = false
				w.emittedText = false
				w.inThinking = false
				w.mu.Unlock()

			case "content_block_start":
				switch frame.Event.ContentBlock.Type {
				case "thinking":
					w.mu.Lock()
					w.inThinking = true
					w.mu.Unlock()

				case "tool_use":
					var emitFn core.VoiceTurnEventSink
					var preToolProgress string
					w.mu.Lock()
					w.inThinking = false
					w.activeTools++
					// Discard pre-tool msgText so final fullText never concatenates intermediate tool-step prose.
					w.msgText.Reset()
					if w.tickText.Len() > 0 {
						preToolProgress = strings.TrimSpace(w.tickText.String())
						w.tickText.Reset()
						emitFn = w.activeEmit
					} else if w.emittedText {
						emitFn = w.activeEmit
						preToolProgress = "..."
					}
					w.emittedText = false
					w.mu.Unlock()
					if emitFn != nil && preToolProgress != "" {
						emitFn(core.EventInterTickProgress, preToolProgress)
					}

				default:
					w.mu.Lock()
					w.inThinking = false
					if frame.Event.ContentBlock.Phase == "commentary" {
						w.sawCommentary = true
					}
					w.mu.Unlock()
				}

			case "content_block_stop":
				w.mu.Lock()
				w.inThinking = false
				w.mu.Unlock()

			case "content_block_delta":
				if frame.Event.Delta.Type == "text_delta" && frame.Event.Delta.Text != "" {
					var emitFn core.VoiceTurnEventSink
					delta := frame.Event.Delta.Text
					w.mu.Lock()
					if !w.inThinking {
						w.tickText.WriteString(delta)
						if !w.sawCommentary && w.activeTools == 0 {
							w.msgText.WriteString(delta)
							w.emittedText = true
							emitFn = w.activeEmit
						}
					}
					w.mu.Unlock()
					if emitFn != nil {
						emitFn(core.EventAssistantDelta, delta)
					}
				}

			case "message_delta":
				if frame.Event.Delta.StopReason == "tool_use" {
					var emitFn core.VoiceTurnEventSink
					var progress string
					w.mu.Lock()
					if w.activeTools == 0 {
						w.activeTools = 1
					}
					w.msgText.Reset()
					if !w.emittedText && w.tickText.Len() > 0 {
						progress = strings.TrimSpace(w.tickText.String())
						w.tickText.Reset()
						emitFn = w.activeEmit
					}
					w.emittedText = false
					w.mu.Unlock()
					if emitFn != nil && progress != "" {
						emitFn(core.EventInterTickProgress, progress)
					}
				} else if frame.Event.Delta.StopReason != "" {
					w.mu.Lock()
					if w.msgText.Len() > 0 {
						w.fullText.Reset()
						w.fullText.WriteString(w.msgText.String())
					}
					w.mu.Unlock()
				}
			}

		case "tool_result", "user":
			toolResultsCount := 0
			if frame.Type == "tool_result" {
				toolResultsCount = 1
			}
			for _, c := range frame.Message.Content {
				if c.Type == "tool_result" {
					toolResultsCount++
				}
			}
			if toolResultsCount > 0 {
				w.mu.Lock()
				w.activeTools -= toolResultsCount
				if w.activeTools <= 0 {
					w.activeTools = 0
					w.toolCond.Broadcast()
				}
				w.mu.Unlock()
			}

		case "progress":
			var emitFn core.VoiceTurnEventSink
			w.mu.Lock()
			emitFn = w.activeEmit
			w.mu.Unlock()
			if emitFn != nil && strings.TrimSpace(frame.Result) != "" {
				emitFn(core.EventInterTickProgress, strings.TrimSpace(frame.Result))
			}

		case "result":
			w.mu.Lock()
			emitFn := w.activeEmit
			finalText := frame.Result
			if finalText == "" {
				if w.fullText.Len() > 0 {
					finalText = w.fullText.String()
				} else {
					finalText = w.msgText.String()
				}
			}
			isInterrupted := frame.Subtype == "interrupted"
			isErr := frame.IsError
			var next *queuedClaudeTurn
			if len(w.queue) > 0 && !isInterrupted {
				item := w.queue[0]
				w.queue = w.queue[1:]
				next = &item
			}
			if next != nil {
				w.busy = true
				w.resetTurnBuffersLocked(next.emit)
			} else {
				w.busy = false
				w.activeEmit = nil
			}
			w.activeTools = 0
			w.toolCond.Broadcast()
			w.idleCond.Broadcast()
			w.mu.Unlock()

			if emitFn != nil && !isInterrupted {
				if isErr {
					emitFn(core.EventTurnFailed, finalText)
				} else {
					emitFn(core.EventTurnCompleted, finalText)
				}
			}
			if next != nil {
				if err := w.sendUserFrame(next.turn); err != nil {
					next.emit(core.EventTurnFailed, err.Error())
					w.mu.Lock()
					w.busy = false
					w.activeEmit = nil
					w.idleCond.Broadcast()
					w.mu.Unlock()
				}
			}
		}
	}

	var failedSinks []core.VoiceTurnEventSink
	w.mu.Lock()
	w.closed = true
	w.busy = false
	w.activeTools = 0
	if w.activeEmit != nil {
		failedSinks = append(failedSinks, w.activeEmit)
		w.activeEmit = nil
	}
	for _, q := range w.queue {
		if q.emit != nil {
			failedSinks = append(failedSinks, q.emit)
		}
	}
	w.queue = nil
	w.toolCond.Broadcast()
	w.idleCond.Broadcast()
	w.mu.Unlock()

	_ = w.proc.Close()
	for _, sink := range failedSinks {
		sink(core.EventTurnFailed, "claude runtime disconnected")
	}
}
