package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"sync"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

var claudeUUID = regexp.MustCompile(`^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$`)

// StreamProcess abstracts a bidirectional Claude Code `stream-json` stdio session.
type StreamProcess interface {
	io.ReadWriteCloser
}

type execClaudeProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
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

// SpawnClaudeStreamProcess starts `claude --input-format stream-json --output-format stream-json --include-partial-messages --verbose --resume <sessionID>`.
func SpawnClaudeStreamProcess(ctx context.Context, claudeBin, conversationID string, extraArgs ...string) (StreamProcess, error) {
	if strings.TrimSpace(claudeBin) == "" {
		claudeBin = "claude"
	}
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
	return &execClaudeProcess{cmd: cmd, stdin: stdin, stdout: stdout}, nil
}

type queuedClaudeTurn struct {
	turn core.InboundVoiceTurn
	emit core.VoiceTurnEventSink
}

type claudeSessionWorker struct {
	convID  string
	proc    StreamProcess
	writeMu sync.Mutex

	mu          sync.Mutex
	busy        bool
	inToolUse   bool
	toolCond    *sync.Cond
	idleCond    *sync.Cond
	activeEmit  core.VoiceTurnEventSink
	tickText    strings.Builder
	fullText    strings.Builder
	sawToolBlock bool
	emittedText bool
	queue       []queuedClaudeTurn
	closed      bool
}

// VoiceAdapter delivers voice turns into existing Claude Code sessions via bidirectional stream-json.
type VoiceAdapter struct {
	spawn   func(ctx context.Context, conversationID string) (StreamProcess, error)
	mu      sync.Mutex
	workers map[string]*claudeSessionWorker
}

func NewVoiceAdapter(spawn func(ctx context.Context, conversationID string) (StreamProcess, error)) *VoiceAdapter {
	return &VoiceAdapter{
		spawn:   spawn,
		workers: make(map[string]*claudeSessionWorker),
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
	list := make([]*claudeSessionWorker, 0, len(a.workers))
	for k, w := range a.workers {
		delete(a.workers, k)
		list = append(list, w)
	}
	a.mu.Unlock()
	for _, w := range list {
		_ = w.proc.Close()
	}
	return nil
}

func (a *VoiceAdapter) ensureWorker(ctx context.Context, convID string) (*claudeSessionWorker, error) {
	norm := strings.ToLower(strings.TrimSpace(convID))
	if !claudeUUID.MatchString(norm) {
		return nil, errors.New("invalid claude conversation UUID")
	}
	a.mu.Lock()
	existing := a.workers[norm]
	a.mu.Unlock()
	if existing != nil && !existing.isClosed() {
		return existing, nil
	}

	proc, err := a.spawn(ctx, norm)
	if err != nil {
		return nil, err
	}
	w := &claudeSessionWorker{
		convID: norm,
		proc:   proc,
	}
	w.toolCond = sync.NewCond(&w.mu)
	w.idleCond = sync.NewCond(&w.mu)

	a.mu.Lock()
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
	_, err := a.ensureWorker(ctx, session.ConversationID)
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
	w, err := a.ensureWorker(ctx, norm)
	if err != nil {
		return core.DeliveryRuntimeOffline, err
	}
	return w.deliver(ctx, turn, emit)
}

func (w *claudeSessionWorker) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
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
		w.activeEmit = emit
		w.tickText.Reset()
		w.fullText.Reset()
		w.sawToolBlock = false
		w.emittedText = false
		w.mu.Unlock()

		if err := w.sendUserFrame(turn); err != nil {
			w.mu.Lock()
			w.busy = false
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
		doneWait := make(chan struct{})
		go func() {
			w.mu.Lock()
			for w.busy && !w.closed {
				w.idleCond.Wait()
			}
			w.mu.Unlock()
			close(doneWait)
		}()
		select {
		case <-doneWait:
		case <-ctx.Done():
			return core.DeliveryRuntimeOffline, ctx.Err()
		}

		w.mu.Lock()
		w.busy = true
		w.activeEmit = emit
		w.tickText.Reset()
		w.fullText.Reset()
		w.sawToolBlock = false
		w.emittedText = false
		w.mu.Unlock()

		if err := w.sendUserFrame(turn); err != nil {
			return core.DeliveryRuntimeOffline, err
		}
		return core.DeliveryInterruptedAndStarted, nil

	default: // PolicySteer: wait for active tool step completion before writing mid-run user frame into stdin!
		for w.inToolUse && w.busy && !w.closed {
			w.toolCond.Wait()
		}
		if w.closed {
			w.mu.Unlock()
			return core.DeliveryRuntimeOffline, io.ErrClosedPipe
		}
		w.busy = true
		w.activeEmit = emit
		w.tickText.Reset()
		w.fullText.Reset()
		w.sawToolBlock = false
		w.emittedText = false
		w.mu.Unlock()

		if err := w.sendUserFrame(turn); err != nil {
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
				w.sawToolBlock = false
				w.emittedText = false
				w.mu.Unlock()

			case "content_block_start":
				if frame.Event.ContentBlock.Type == "tool_use" {
					var emitFn core.VoiceTurnEventSink
					var preToolProgress string
					w.mu.Lock()
					w.inToolUse = true
					w.sawToolBlock = true
					if w.tickText.Len() > 0 {
						preToolProgress = strings.TrimSpace(w.tickText.String())
						w.tickText.Reset()
						emitFn = w.activeEmit
					}
					w.mu.Unlock()
					if emitFn != nil && preToolProgress != "" && !w.emittedAsDelta() {
						emitFn(core.EventInterTickProgress, preToolProgress)
					}
				} else if frame.Event.ContentBlock.Phase == "commentary" {
					w.mu.Lock()
					w.sawToolBlock = true
					w.mu.Unlock()
				}

			case "content_block_delta":
				if frame.Event.Delta.Type == "text_delta" && frame.Event.Delta.Text != "" {
					var emitFn core.VoiceTurnEventSink
					delta := frame.Event.Delta.Text
					w.mu.Lock()
					w.tickText.WriteString(delta)
					if !w.sawToolBlock {
						w.fullText.WriteString(delta)
						w.emittedText = true
						emitFn = w.activeEmit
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
					w.inToolUse = true
					if !w.emittedText && w.tickText.Len() > 0 {
						progress = strings.TrimSpace(w.tickText.String())
						w.tickText.Reset()
						emitFn = w.activeEmit
					}
					w.mu.Unlock()
					if emitFn != nil && progress != "" {
						emitFn(core.EventInterTickProgress, progress)
					}
				}
			}

		case "tool_result", "user":
			// Tool execution step finished; wake any pending steer waiter!
			hasToolResult := frame.Type == "tool_result"
			for _, c := range frame.Message.Content {
				if c.Type == "tool_result" {
					hasToolResult = true
				}
			}
			if hasToolResult {
				w.mu.Lock()
				w.inToolUse = false
				w.toolCond.Broadcast()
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
				finalText = w.fullText.String()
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
				w.activeEmit = next.emit
				w.tickText.Reset()
				w.fullText.Reset()
				w.sawToolBlock = false
				w.emittedText = false
			} else {
				w.busy = false
				w.activeEmit = nil
			}
			w.inToolUse = false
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
				_ = w.sendUserFrame(next.turn)
			}
		}
	}

	w.mu.Lock()
	w.closed = true
	w.busy = false
	w.inToolUse = false
	w.toolCond.Broadcast()
	w.idleCond.Broadcast()
	w.mu.Unlock()
}

func (w *claudeSessionWorker) emittedAsDelta() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.emittedText
}
