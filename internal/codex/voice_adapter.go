package codex

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

// AppServerTransport abstracts a bidirectional JSON-RPC stream to Codex App Server.
type AppServerTransport interface {
	io.ReadWriteCloser
}

// VoiceDeliveryError exposes a fixed diagnostic code. The underlying error may
// contain local paths or server messages and must never be sent to the bridge.
type VoiceDeliveryError struct {
	reason string
	cause  error
}

func (e *VoiceDeliveryError) Reason() string { return e.reason }
func (e *VoiceDeliveryError) Error() string  { return e.reason }
func (e *VoiceDeliveryError) Unwrap() error  { return e.cause }

func deliveryError(reason string, err error) error {
	var existing *VoiceDeliveryError
	if errors.As(err, &existing) {
		return existing
	}
	return &VoiceDeliveryError{reason: reason, cause: err}
}

func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0
}

// ResolveCodexBinary honors an explicit override without silently running a
// different installation. Automatic discovery also works outside a login shell.
func ResolveCodexBinary(configured string) (string, error) {
	return resolveCodexBinary(configured, "/")
}

func resolveCodexBinary(configured, root string) (string, error) {
	name := strings.TrimSpace(configured)
	if name == "" {
		name = strings.TrimSpace(os.Getenv("NEARIC_CODEX_BIN"))
	}
	if name != "" {
		if strings.ContainsRune(name, os.PathSeparator) {
			if executable(name) {
				return name, nil
			}
		} else if path, err := exec.LookPath(name); err == nil && executable(path) {
			return path, nil
		}
		return "", deliveryError("codex_binary_missing", exec.ErrNotFound)
	}
	if path, err := exec.LookPath("codex"); err == nil && executable(path) {
		return path, nil
	}
	home, _ := os.UserHomeDir()
	for _, base := range []string{root, home} {
		if !filepath.IsAbs(base) {
			continue
		}
		for _, bundle := range []string{
			"Applications/ChatGPT.app/Contents/Resources/codex-cli/bin/codex",
			"Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex",
			"Applications/Codex.app/Contents/Resources/codex-cli/bin/codex",
			"Applications/Codex.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex",
			"Applications/Codex.app/Contents/Resources/codex",
		} {
			if path := filepath.Join(base, bundle); executable(path) {
				return path, nil
			}
		}
	}
	for _, profile := range []string{strings.TrimSpace(os.Getenv("CODEX_HOME")), filepath.Join(home, ".codex")} {
		if filepath.IsAbs(profile) {
			if path := daemonReleaseBinary(profile); path != "" {
				return path, nil
			}
		}
	}
	paths := []string{filepath.Join(root, "opt/homebrew/bin/codex"), filepath.Join(root, "usr/local/bin/codex")}
	if filepath.IsAbs(home) {
		paths = append(paths, filepath.Join(home, ".local/bin/codex"), filepath.Join(home, ".npm-global/bin/codex"))
	}
	for _, path := range paths {
		if executable(path) {
			return path, nil
		}
	}
	return "", deliveryError("codex_binary_missing", exec.ErrNotFound)
}

func daemonReleaseBinary(profile string) string {
	dir := filepath.Join(profile, "packages/app-server-daemon/releases")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	// Compare numeric components so 0.10.0 precedes 0.9.0. Break ties by name.
	components := func(name string) []string {
		return strings.FieldsFunc(name, func(r rune) bool { return r < '0' || r > '9' })
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		order := slices.CompareFunc(components(b.Name()), components(a.Name()), func(x, y string) int {
			x, y = strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0")
			if len(x) != len(y) {
				return cmp.Compare(len(x), len(y))
			}
			return strings.Compare(x, y)
		})
		if order != 0 {
			return order
		}
		return strings.Compare(b.Name(), a.Name())
	})
	for _, entry := range entries {
		if entry.IsDir() {
			if path := filepath.Join(dir, entry.Name(), "bin/codex"); executable(path) {
				return path
			}
		}
	}
	return ""
}

type stdioProcTransport struct {
	closeOnce sync.Once
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
}

// A private stdio child holds the OS writer lock of every resumed thread for
// its whole lifetime. Shared sockets never release on idle: other clients of
// the same owner keep the thread loaded anyway.
type idleReleasableTransport interface {
	releaseWhenIdle() bool
}

func (p *stdioProcTransport) releaseWhenIdle() bool { return true }

func releasesWhenIdle(tr AppServerTransport) bool {
	r, ok := tr.(idleReleasableTransport)
	return ok && r.releaseWhenIdle()
}

func (p *stdioProcTransport) Read(b []byte) (int, error)  { return p.stdout.Read(b) }
func (p *stdioProcTransport) Write(b []byte) (int, error) { return p.stdin.Write(b) }
func (p *stdioProcTransport) Close() error {
	p.closeOnce.Do(func() {
		_ = p.stdin.Close()
		_ = p.stdout.Close()
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
	})
	return nil
}

// appServerControlSocket returns the shared socket of `codex app-server daemon`
// when it exists: $CODEX_HOME/app-server-control/app-server-control.sock, or
// ~/.codex/app-server-control/app-server-control.sock without CODEX_HOME.
func appServerControlSocket() string {
	profile := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if profile == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		profile = filepath.Join(home, ".codex")
	}
	if !filepath.IsAbs(profile) {
		return ""
	}
	path := filepath.Join(profile, "app-server-control", "app-server-control.sock")
	info, err := os.Stat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return ""
	}
	return path
}

// dialAppServerURL connects an explicit endpoint:
//   - ws+unix:///path and ws://host:port always use WebSocket;
//   - unix:///path uses WebSocket like `codex app-server --listen unix://PATH`
//     and falls back to raw newline-delimited JSON only when the peer does not
//     answer the HTTP Upgrade at all;
//   - tcp://host:port uses raw newline-delimited JSON.
func dialAppServerURL(ctx context.Context, endpoint string) (AppServerTransport, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, deliveryError("codex_dial_failed", err)
	}
	var d net.Dialer
	var tr AppServerTransport
	switch strings.ToLower(u.Scheme) {
	case "ws+unix":
		tr, err = dialWebSocket(ctx, "unix", u.Path, "localhost", "/")
	case "ws":
		tr, err = dialWebSocket(ctx, "tcp", u.Host, u.Host, u.RequestURI())
	case "unix":
		tr, err = dialWebSocket(ctx, "unix", u.Path, "localhost", "/")
		if errors.Is(err, errNotWebSocket) {
			tr, err = d.DialContext(ctx, "unix", u.Path)
		}
	case "tcp":
		tr, err = d.DialContext(ctx, "tcp", u.Host)
	default:
		err = errors.New("unsupported Codex App Server URL scheme")
	}
	if err != nil {
		return nil, deliveryError("codex_dial_failed", err)
	}
	return tr, nil
}

// SpawnAppServerTransport selects the fastest available Codex App Server:
//  1. NEARIC_CODEX_APP_SERVER_URL (ws+unix://, ws://, unix:// or tcp://);
//  2. the live shared control socket of `codex app-server daemon`, which
//     Codex CLI, TUI and SSH workspaces also use, so a voice turn reaches the
//     same owner as the keyboard without a second writer;
//  3. a private `codex app-server --stdio` child.
//
// The adapter calls the dial function again after every disconnect, so a
// restarted daemon is discovered anew.
func SpawnAppServerTransport(ctx context.Context, codexBinary string, extraArgs ...string) (AppServerTransport, error) {
	if endpoint := strings.TrimSpace(os.Getenv("NEARIC_CODEX_APP_SERVER_URL")); endpoint != "" {
		return dialAppServerURL(ctx, endpoint)
	}
	if socket := appServerControlSocket(); socket != "" {
		// A stale socket of a stopped daemon falls through to a private child.
		if tr, err := dialWebSocket(ctx, "unix", socket, "localhost", "/"); err == nil {
			return tr, nil
		}
	}
	binary, err := ResolveCodexBinary(codexBinary)
	if err != nil {
		return nil, err
	}
	args := append([]string{"app-server", "--stdio"}, extraArgs...)
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(os.Environ(), "PATH="+core.VoiceBridgePath())
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, deliveryError("codex_spawn_failed", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, deliveryError("codex_spawn_failed", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, deliveryError("codex_spawn_failed", err)
	}
	return &stdioProcTransport{cmd: cmd, stdin: stdin, stdout: stdout}, nil
}

type activeCodexTurn struct {
	voiceTurnID      string
	appTurnID        string
	interruptPending bool
	// foreign marks a turn started by another client of the same owner (for
	// example the keyboard in Codex CLI or TUI). It has no voice sink until a
	// voice steer adopts it, and its passive voicing stays with the observer.
	foreign        bool
	emit           core.VoiceTurnEventSink
	fullText       strings.Builder
	commentaryItem map[string]bool
	commentaryBuf  map[string]*strings.Builder
	activeTools    map[string]struct{}
	toolStepCond   *sync.Cond
	doneCh         chan struct{}
}

type queuedCodexTurn struct {
	turn core.InboundVoiceTurn
	emit core.VoiceTurnEventSink
}

// Defaults for releasing the writer lock held by a private stdio child.
const (
	defaultStdioIdleGrace    = 4 * time.Second
	defaultStdioPrewarmGrace = 20 * time.Second
	defaultLockQueueTTL      = 3 * time.Minute
	voiceAppTurnTTL          = 10 * time.Minute
)

// defaultForeignIdleGrace bounds how long a keyboard turn stays tracked after
// its thread reported idle without a turn/completed.
const (
	defaultForeignIdleGrace = 2 * time.Second
	defaultSteerToolWait    = 800 * time.Millisecond
	defaultInterruptWait    = 10 * time.Second
)

// VoiceAdapter connects ConnectorVoiceBridge to existing conversations in Codex App Server.
type VoiceAdapter struct {
	dial       func(ctx context.Context) (AppServerTransport, error)
	baseCtx    context.Context
	baseCancel context.CancelFunc

	connectMu     sync.Mutex
	mu            sync.Mutex
	transport     AppServerTransport
	writeMu       sync.Mutex
	nextRPCID     atomic.Int64
	pendingRPC    map[int64]chan rpcWireReply
	resumedThread map[string]bool
	activeByConv  map[string]*activeCodexTurn
	queueByConv   map[string][]queuedCodexTurn
	closed        bool

	// Idle release of a private stdio child (see armIdleReleaseLocked).
	idleGrace        time.Duration
	prewarmGrace     time.Duration
	foreignIdleGrace time.Duration
	steerToolWait    time.Duration
	interruptWait    time.Duration
	busy             int
	idleTimer        *time.Timer
	idleDeadline     time.Time

	// Voice turns handed to Codex's own queue because another process owns
	// the thread, and Codex turn IDs that already have a voice sink.
	lockQueueTTL  time.Duration
	lockQueued    map[string][]*lockQueuedTurn
	voiceAppTurns map[string]time.Time
	// finishedTurns lists recently finished Codex turn IDs.
	finishedTurns map[string]time.Time

	obsMu     sync.Mutex
	observers map[string]context.CancelFunc
}

type rpcWireReply struct {
	Result json.RawMessage
	Err    error
}

// rpcError keeps the JSON-RPC error code so callers can recognize specific
// server conditions. Its text never crosses the bridge boundary.
type rpcError struct {
	Code    int
	Message string
}

func (e *rpcError) Error() string { return fmt.Sprintf("rpc %d: %s", e.Code, e.Message) }

// isActiveWriterConflict reports the error Codex returns from thread/resume
// when another app-server process holds the thread's writer lock.
func isActiveWriterConflict(err error) bool {
	var re *rpcError
	return errors.As(err, &re) && re.Code == -32600 && strings.Contains(re.Message, "already has an active writer")
}

// isArchivedSessionError reports the error Codex App Server returns when the
// target session has been archived (code -32600, "... is archived ...").
func isArchivedSessionError(err error) bool {
	var re *rpcError
	return errors.As(err, &re) && re.Code == -32600 && strings.Contains(strings.ToLower(re.Message), "is archived")
}

func (a *VoiceAdapter) deliveryFailureStatus(convID string, err error) core.VoiceDeliveryStatus {
	if isArchivedSessionError(err) {
		a.mu.Lock()
		delete(a.resumedThread, convID)
		a.mu.Unlock()
		return core.DeliverySessionArchived
	}
	return core.DeliveryRuntimeOffline
}

func NewVoiceAdapter(dial func(ctx context.Context) (AppServerTransport, error)) *VoiceAdapter {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &VoiceAdapter{
		dial:             dial,
		baseCtx:          baseCtx,
		baseCancel:       baseCancel,
		pendingRPC:       make(map[int64]chan rpcWireReply),
		resumedThread:    make(map[string]bool),
		activeByConv:     make(map[string]*activeCodexTurn),
		queueByConv:      make(map[string][]queuedCodexTurn),
		idleGrace:        defaultStdioIdleGrace,
		prewarmGrace:     defaultStdioPrewarmGrace,
		foreignIdleGrace: defaultForeignIdleGrace,
		steerToolWait:    defaultSteerToolWait,
		interruptWait:    defaultInterruptWait,
		lockQueueTTL:     defaultLockQueueTTL,
		lockQueued:       make(map[string][]*lockQueuedTurn),
		voiceAppTurns:    make(map[string]time.Time),
		finishedTurns:    make(map[string]time.Time),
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
	if a.idleTimer != nil {
		a.idleTimer.Stop()
	}
	var failed []core.VoiceTurnEventSink
	for convID, list := range a.lockQueued {
		delete(a.lockQueued, convID)
		for _, item := range list {
			if item.timer != nil {
				item.timer.Stop()
			}
			failed = append(failed, item.emit)
		}
	}
	a.mu.Unlock()
	a.baseCancel()
	a.stopAllObservers()
	for _, emit := range failed {
		emit(core.EventTurnFailed, "codex runtime disconnected")
	}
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
	// Prewarm and delivery can race. Do not publish a half-initialized
	// connection to a second caller.
	a.connectMu.Lock()
	defer a.connectMu.Unlock()
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return deliveryError("transport_closed", net.ErrClosed)
	}
	if a.transport != nil {
		a.mu.Unlock()
		return nil
	}
	baseCtx := a.baseCtx
	a.mu.Unlock()

	tr, err := a.dial(baseCtx)
	if err != nil {
		return deliveryError("codex_dial_failed", err)
	}

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		_ = tr.Close()
		return deliveryError("transport_closed", net.ErrClosed)
	}
	a.transport = tr
	a.mu.Unlock()

	go a.readLoop(tr)

	_, err = a.rpcCall(ctx, "initialize", map[string]any{
		"clientInfo": map[string]any{"name": "nearic_voice_bridge", "version": "1.0.0"},
		// thread/queue/add is an experimental method in Codex 0.177.
		"capabilities": map[string]any{"experimentalApi": true},
	})
	if err == nil {
		err = a.writeJSON(map[string]any{"method": "initialized"})
	}
	if err != nil {
		a.mu.Lock()
		if a.transport == tr {
			a.transport = nil
		}
		a.mu.Unlock()
		_ = tr.Close()
		return deliveryError("codex_initialize_failed", err)
	}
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
	raw, err := a.rpcCall(ctx, "thread/resume", map[string]any{
		"threadId":     normID,
		"excludeTurns": true,
	})
	if err != nil {
		return deliveryError("codex_thread_resume_failed", err)
	}
	a.mu.Lock()
	a.resumedThread[normID] = true
	a.mu.Unlock()

	// On a shared owner the thread may already run a turn started elsewhere.
	var resp struct {
		Thread struct {
			Status struct {
				Type string `json:"type"`
			} `json:"status"`
		} `json:"thread"`
	}
	if json.Unmarshal(raw, &resp) == nil && resp.Thread.Status.Type == "active" {
		a.adoptRunningTurn(ctx, normID)
	}
	return nil
}

// adoptRunningTurn registers the in-progress turn of a freshly resumed thread
// as a foreign turn, so the mid-work policy applies to it.
func (a *VoiceAdapter) adoptRunningTurn(ctx context.Context, convID string) {
	raw, err := a.rpcCall(ctx, "thread/turns/list", map[string]any{
		"threadId":  convID,
		"limit":     1,
		"itemsView": "notLoaded",
	})
	if err != nil {
		return
	}
	var page struct {
		Data []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &page) != nil || len(page.Data) == 0 || page.Data[0].Status != "inProgress" || page.Data[0].ID == "" {
		return
	}
	a.mu.Lock()
	a.registerForeignTurnLocked(convID, page.Data[0].ID)
	a.mu.Unlock()
}

// registerForeignTurnLocked tracks a turn this adapter did not start.
func (a *VoiceAdapter) registerForeignTurnLocked(convID, appTurnID string) {
	if a.closed || appTurnID == "" || a.finishedTurnLocked(appTurnID) || a.activeByConv[convID] != nil {
		return
	}
	st := a.newTurnState("", nil)
	st.foreign = true
	st.appTurnID = appTurnID
	a.activeByConv[convID] = st
	a.stopIdleTimerLocked()
}

func (a *VoiceAdapter) Prewarm(ctx context.Context, session core.BindingTarget) error {
	a.beginOp()
	defer a.endOp(a.prewarmGrace)
	return a.ensureThreadResumed(ctx, session.ConversationID)
}

// beginOp and endOp bracket every public call that may use the transport, so
// an idle stdio child is never released in the middle of a delivery.
func (a *VoiceAdapter) beginOp() {
	a.mu.Lock()
	a.busy++
	a.stopIdleTimerLocked()
	a.idleDeadline = time.Time{}
	a.mu.Unlock()
}

func (a *VoiceAdapter) endOp(grace time.Duration) {
	a.mu.Lock()
	a.busy--
	a.armIdleReleaseLocked(grace)
	a.mu.Unlock()
}

func (a *VoiceAdapter) stopIdleTimerLocked() {
	if a.idleTimer != nil {
		a.idleTimer.Stop()
		a.idleTimer = nil
	}
}

// armIdleReleaseLocked schedules closing a private `codex app-server --stdio`
// child once nothing is in flight. The child holds the OS writer lock
// ($CODEX_HOME/thread-writer-locks/<threadId>.lock) of every thread it resumed
// for as long as it lives; thread/unsubscribe only unloads the thread after
// Codex's own unload delay. Exiting the child releases the lock at once, so
// the owner can open the chat in Codex Desktop again. The next voice turn
// starts a fresh child and resumes the thread.
func (a *VoiceAdapter) armIdleReleaseLocked(grace time.Duration) {
	if a.closed || a.transport == nil || grace <= 0 || !releasesWhenIdle(a.transport) || !a.idleLocked() {
		return
	}
	deadline := time.Now().Add(grace)
	if deadline.Before(a.idleDeadline) {
		deadline = a.idleDeadline
	}
	a.idleDeadline = deadline
	a.stopIdleTimerLocked()
	tr := a.transport
	a.idleTimer = time.AfterFunc(time.Until(deadline), func() { a.releaseIdleTransport(tr) })
}

func (a *VoiceAdapter) idleLocked() bool {
	return a.busy == 0 && len(a.activeByConv) == 0 && len(a.queueByConv) == 0 && len(a.pendingRPC) == 0
}

func (a *VoiceAdapter) releaseIdleTransport(tr AppServerTransport) {
	// connectMu excludes a concurrent initialize on the same transport.
	a.connectMu.Lock()
	a.mu.Lock()
	if a.closed || a.transport != tr || time.Now().Before(a.idleDeadline) || !a.idleLocked() {
		a.mu.Unlock()
		a.connectMu.Unlock()
		return
	}
	a.transport = nil
	a.idleTimer = nil
	a.idleDeadline = time.Time{}
	clear(a.resumedThread)
	a.mu.Unlock()
	a.connectMu.Unlock()
	_ = tr.Close()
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
	a.beginOp()
	defer a.endOp(a.idleGrace)
	if err := a.ensureThreadResumed(ctx, convID); err != nil {
		if isArchivedSessionError(err) {
			return a.deliveryFailureStatus(convID, err), err
		}
		// FIXME(codex-desktop-active-writer): Local ChatGPT.app holds the
		// writer lock in a private stdio server. Remove the 0–10 s queue
		// fallback once it shares app-server-control.sock.
		var failure *VoiceDeliveryError
		if errors.As(err, &failure) && failure.Reason() == "codex_thread_resume_failed" && isActiveWriterConflict(err) {
			return a.enqueueForLockedThread(ctx, convID, turn, emit)
		}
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
			return a.deliveryFailureStatus(convID, err), err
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
			if _, err := a.rpcCall(ctx, "turn/interrupt", map[string]any{
				"threadId": convID,
				"turnId":   prevAppTurnID,
			}); err != nil {
				return a.deliveryFailureStatus(convID, err), err
			}
		}
		intWait := a.interruptWait
		if intWait <= 0 {
			intWait = defaultInterruptWait
		}
		intTimer := time.NewTimer(intWait)
		select {
		case <-prevDone:
			intTimer.Stop()
		case <-intTimer.C:
			a.clearTurnState(convID, running)
		case <-ctx.Done():
			intTimer.Stop()
			return core.DeliveryRuntimeOffline, rpcContextError(ctx)
		}

		a.mu.Lock()
		state := a.newTurnState(turn.TurnID, emit)
		a.activeByConv[convID] = state
		a.mu.Unlock()
		if err := a.startAppTurn(ctx, convID, state, turn); err != nil {
			a.clearTurnState(convID, state)
			return a.deliveryFailureStatus(convID, err), err
		}
		return core.DeliveryInterruptedAndStarted, nil

	default: // PolicySteer: wait up to steerToolWait for active foreground tool boundary, then steer or queue without blocking ACK.
		waitDur := a.steerToolWait
		if waitDur <= 0 {
			waitDur = defaultSteerToolWait
		}
		deadline := time.Now().Add(waitDur)
		wakeTimer := time.AfterFunc(waitDur, func() {
			a.mu.Lock()
			running.toolStepCond.Broadcast()
			a.mu.Unlock()
		})
		stopWake := context.AfterFunc(ctx, func() {
			a.mu.Lock()
			running.toolStepCond.Broadcast()
			a.mu.Unlock()
		})
		for (running.appTurnID == "" || len(running.activeTools) > 0) &&
			a.activeByConv[convID] == running && !a.closed && ctx.Err() == nil {
			if !time.Now().Before(deadline) {
				break
			}
			running.toolStepCond.Wait()
		}
		wakeTimer.Stop()
		stopWake()
		if ctx.Err() != nil {
			a.mu.Unlock()
			return core.DeliveryRuntimeOffline, rpcContextError(ctx)
		}
		if a.closed {
			a.mu.Unlock()
			return core.DeliveryRuntimeOffline, deliveryError("transport_closed", net.ErrClosed)
		}
		if a.activeByConv[convID] != running {
			// Active turn completed right at the boundary; start clean turn immediately.
			state := a.newTurnState(turn.TurnID, emit)
			a.activeByConv[convID] = state
			a.mu.Unlock()
			if err := a.startAppTurn(ctx, convID, state, turn); err != nil {
				a.clearTurnState(convID, state)
				return a.deliveryFailureStatus(convID, err), err
			}
			return core.DeliveryInjectedSteer, nil
		}
		if running.appTurnID == "" {
			// Running turn still has no server turn ID after steerToolWait; queue cleanly so ACK returns immediately.
			a.queueByConv[convID] = append(a.queueByConv[convID], queuedCodexTurn{
				turn: turn,
				emit: emit,
			})
			a.mu.Unlock()
			return core.DeliveryQueued, nil
		}

		prevVoiceTurnID := running.voiceTurnID
		prevEmit := running.emit
		prevText := running.fullText.String()
		running.voiceTurnID = turn.TurnID
		running.emit = emit
		running.fullText.Reset()
		appTurnID := running.appTurnID
		// From now on the steered turn speaks through the voice sink; the
		// transcript observer must not voice its remainder a second time.
		a.claimVoiceAppTurnLocked(appTurnID)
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
				if prevEmit == nil {
					delete(a.voiceAppTurns, strings.ToLower(appTurnID))
				}
				running.fullText.Reset()
				running.fullText.WriteString(prevText)
				a.mu.Unlock()
				return a.deliveryFailureStatus(convID, err), deliveryError("codex_steer_failed", err)
			}
			if a.activeByConv[convID] == nil && !a.closed {
				state := a.newTurnState(turn.TurnID, emit)
				a.activeByConv[convID] = state
				a.mu.Unlock()
				if startErr := a.startAppTurn(ctx, convID, state, turn); startErr != nil {
					a.clearTurnState(convID, state)
					return a.deliveryFailureStatus(convID, startErr), startErr
				}
				return core.DeliveryInjectedSteer, nil
			}
			a.mu.Unlock()
			return a.deliveryFailureStatus(convID, err), deliveryError("codex_steer_failed", err)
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
	if a.activeByConv[convID] != st {
		a.mu.Unlock()
		return
	}
	delete(a.activeByConv, convID)
	a.rememberFinishedTurnLocked(st.appTurnID)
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
			if len(q) == 1 {
				delete(a.queueByConv, convID)
			} else {
				a.queueByConv[convID] = q[1:]
			}
			next = &item
		}
	}
	var nextState *activeCodexTurn
	baseCtx := a.baseCtx
	if next != nil {
		nextState = a.newTurnState(next.turn.TurnID, next.emit)
		a.activeByConv[convID] = nextState
	}
	a.armIdleReleaseLocked(a.idleGrace)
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
	if st.emit != nil && st.appTurnID == appTurnID {
		a.claimVoiceAppTurnLocked(appTurnID)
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
		return deliveryError("codex_turn_start_failed", err)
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
		return deliveryError("transport_closed", net.ErrClosed)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	if _, err = tr.Write(data); err != nil {
		return deliveryError("transport_closed", err)
	}
	return nil
}

func rpcContextError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return deliveryError("rpc_timeout", ctx.Err())
	}
	return deliveryError("transport_closed", ctx.Err())
}

func (a *VoiceAdapter) rpcCall(ctx context.Context, method string, params any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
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
		a.armIdleReleaseLocked(a.idleGrace)
		a.mu.Unlock()
		return nil, rpcContextError(ctx)
	case rep := <-ch:
		a.mu.Lock()
		a.armIdleReleaseLocked(a.idleGrace)
		a.mu.Unlock()
		return rep.Result, rep.Err
	}
}

func (a *VoiceAdapter) readLoop(tr AppServerTransport) {
	// EOF can arrive before the adapter is closed. Reap the child even if
	// the transport is already detached when Close runs.
	if proc, ok := tr.(*stdioProcTransport); ok {
		defer proc.Close()
	}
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
					ch <- rpcWireReply{Err: &rpcError{Code: envelope.Error.Code, Message: envelope.Error.Message}}
				} else {
					ch <- rpcWireReply{Result: envelope.Result}
				}
			}
			continue
		}
		if hasID && envelope.Method != "" {
			// An interactive client may own the pending call. Sending an RPC error
			// here would dismiss its prompt. Do not implement experimental input APIs.
			if envelope.Method == "item/tool/requestUserInput" || !releasesWhenIdle(tr) {
				continue
			}
			// A private headless process has no other client for unsupported calls.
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
	if a.transport != nil && a.transport != tr {
		a.mu.Unlock()
		return
	}
	a.transport = nil
	clear(a.resumedThread)
	for id, ch := range a.pendingRPC {
		delete(a.pendingRPC, id)
		ch <- rpcWireReply{Err: deliveryError("transport_closed", io.ErrUnexpectedEOF)}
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
		if st == nil && a.resumedThread[convID] {
			// A client of the same owner (keyboard in CLI, TUI or an SSH
			// workspace) started this turn. Track it so DeliverTurn applies
			// the mid-work policy instead of a conflicting turn/start.
			a.registerForeignTurnLocked(convID, p.Turn.ID)
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()
		if st != nil && p.Turn.ID != "" {
			a.assignAppTurnID(convID, st, p.Turn.ID)
		}

	case "thread/status/changed", "thread/closed":
		var p struct {
			ThreadID string `json:"threadId"`
			Status   struct {
				Type string `json:"type"`
			} `json:"status"`
		}
		if json.Unmarshal(rawParams, &p) != nil {
			return
		}
		convID, ok := normalizeThreadID(p.ThreadID)
		if !ok {
			return
		}
		if method == "thread/status/changed" && p.Status.Type == "active" {
			return
		}
		a.mu.Lock()
		if method == "thread/closed" || p.Status.Type == "notLoaded" {
			delete(a.resumedThread, convID)
		}
		st := a.activeByConv[convID]
		// A missed turn/completed must not leave a keyboard turn tracked
		// forever. Voice turns keep waiting for their own completion. Codex
		// reports the idle status just before turn/completed, so give the
		// regular completion a moment first.
		stale := st != nil && st.foreign && st.emit == nil
		grace := a.foreignIdleGrace
		a.mu.Unlock()
		if stale {
			time.AfterFunc(grace, func() {
				a.mu.Lock()
				still := a.activeByConv[convID] == st && st.emit == nil
				a.mu.Unlock()
				if still {
					a.clearTurnState(convID, st)
				}
			})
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
			if p.Item.Type == "agentMessage" {
				// Starting a new assistant message proves the model entered a fresh reasoning tick;
				// any residual entries in activeTools belong to background PTY commands that already yielded.
				if len(st.activeTools) > 0 {
					clear(st.activeTools)
					st.toolStepCond.Broadcast()
				}
				if p.Item.Phase == "commentary" {
					st.commentaryItem[p.Item.ID] = true
					st.commentaryBuf[p.Item.ID] = &strings.Builder{}
				}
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
		// While the ID of a fresh turn is still unknown, a completion of an
		// already finished turn must not end it.
		if st == nil || (p.Turn.ID != "" && st.appTurnID != p.Turn.ID &&
			(st.appTurnID != "" || a.finishedTurnLocked(p.Turn.ID))) {
			a.mu.Unlock()
			return
		}
		emitFn := st.emit
		finalText := st.fullText.String()
		status := p.Turn.Status
		a.mu.Unlock()

		if status == "interrupted" || status == "cancelled" || emitFn == nil {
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
