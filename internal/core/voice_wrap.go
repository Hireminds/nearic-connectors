//go:build linux || darwin

package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"golang.org/x/sys/unix"
)

// `nearic wrap -- <command>` runs an arbitrary interactive CLI on a private pseudo-terminal,
// passes the owner's keyboard and screen through unchanged and types every spoken BOX turn of
// the wrapped conversation into it as if the owner had typed the line and pressed Enter.

// WrapContextProfile is the NEARIC_CONTEXT_PROFILE given to a wrapped command, so `nearic connect`
// inside it binds a conversation owned by this wrapper rather than the launching shell.
const WrapContextProfile = "wrap"

const (
	wrapDefaultResolveInterval = 2 * time.Second
	wrapMaxResolveInterval     = 10 * time.Second
	wrapDefaultRecheckInterval = 15 * time.Second
	wrapDefaultSubmitDelay     = 120 * time.Millisecond
	wrapOutputDrainTimeout     = 2 * time.Second
	wrapVoiceStopTimeout       = 2 * time.Second
	wrapKillGrace              = 3 * time.Second
)

// WrapOptions configures RunWrap.
type WrapOptions struct {
	// Command is the program and its arguments; Command[0] is looked up in PATH.
	Command []string
	// Env is the complete child environment; nil uses WrapChildEnv(os.Environ()).
	Env []string
	Dir string
	// Stdin and Stdout default to os.Stdin and os.Stdout. A terminal stdin is switched to raw
	// mode and its window size follows SIGWINCH.
	Stdin  io.Reader
	Stdout io.Writer
	// SessionID pins voice input to one Nearic session. Otherwise ResolveSession is polled and
	// the listener follows the session the wrapped conversation is bound to; definitive=false
	// means the answer is unknown (offline) and the current listener is kept.
	SessionID      string
	ResolveSession func(ctx context.Context) (sessionID string, definitive bool)
	// Listen streams spoken turns; nil uses ListenVoiceTurnsCLI.
	Listen func(ctx context.Context, sessionID string, onTurn func(CLIVoiceTurn) error) error
	// Polling cadence before and after a session is bound, and the pause between typing an
	// utterance and pressing Enter (TUIs treat one chunk with a trailing CR as a paste).
	ResolveInterval time.Duration
	RecheckInterval time.Duration
	SubmitDelay     time.Duration
	// ForwardSignals relays SIGINT, SIGTERM, SIGHUP and SIGQUIT to the child process group
	// instead of terminating the wrapper.
	ForwardSignals bool
}

// WrapChildEnv returns the environment for a wrapped command with an isolated conversation
// context. A caller-provided NEARIC_CONTEXT_PROFILE/NEARIC_CONTEXT_ID pair is preserved unless it
// belongs to an outer `nearic wrap`, so nested wrappers never share one conversation.
func WrapChildEnv(base []string) (env []string, profile, contextID string) {
	get := func(key string) string {
		value := ""
		for _, kv := range base {
			if k, v, ok := strings.Cut(kv, "="); ok && k == key {
				value = v
			}
		}
		return value
	}
	profile, contextID = get("NEARIC_CONTEXT_PROFILE"), get("NEARIC_CONTEXT_ID")
	nested := get("NEARIC_WRAPPED") == "1" && profile == WrapContextProfile
	if strings.TrimSpace(profile) == "" || strings.TrimSpace(contextID) == "" || nested {
		profile, contextID = WrapContextProfile, NewOperationID()
	}
	env = make([]string, 0, len(base)+3)
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if k == "NEARIC_WRAPPED" || k == "NEARIC_WRAPPED_SESSION" || k == "NEARIC_CONTEXT_PROFILE" || k == "NEARIC_CONTEXT_ID" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "NEARIC_WRAPPED=1", "NEARIC_CONTEXT_PROFILE="+profile, "NEARIC_CONTEXT_ID="+contextID)
	return env, profile, contextID
}

// FormatWrapVoiceInput renders a spoken turn as one safe input line without the Enter key:
// barge-in context is kept, and control characters that could act as Ctrl-C, EOF, escape
// sequences or premature Enter are folded into spaces.
func FormatWrapVoiceInput(turn CLIVoiceTurn) string {
	text := InboundVoiceTurn{
		Transcript:              turn.Transcript,
		InterruptedSpokenPrefix: turn.InterruptedSpokenPrefix,
		InterruptedPlayedMs:     turn.InterruptedPlayedMs,
		InterruptedTruncated:    turn.InterruptedTruncated,
	}.FormatTurnUserText()
	var b strings.Builder
	pendingSpace := false
	for _, r := range text {
		switch {
		case unicode.IsSpace(r) || unicode.IsControl(r) || r == unicode.ReplacementChar:
			pendingSpace = b.Len() > 0
			continue
		case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			continue // Bidirectional overrides could disguise the typed text.
		}
		if pendingSpace {
			b.WriteByte(' ')
			pendingSpace = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// IsSessionID reports whether s has the form of a Nearic session ID rather than a session name.
func IsSessionID(s string) bool {
	return channelUUID.MatchString(strings.ToLower(strings.TrimSpace(s)))
}

// NewWrapSessionResolver returns a WrapOptions.ResolveSession for a wrapped conversation.
// Without session it follows the binding of (portable, profile, contextID), so a `nearic
// connect` run inside the wrapped command attaches voice input a moment later; it touches the
// service only after that conversation has a local route. With session (a name or ID) it
// follows that existing session.
func NewWrapSessionResolver(profile, contextID, session string, handle func(context.Context, RuntimeRequest) RuntimeResult) func(context.Context) (string, bool) {
	q := RuntimeRequest{Platform: "portable", Profile: profile, Conversation: contextID}
	signedOut := func(outcome any) bool {
		switch outcome {
		case "logged_out", "signed_out", "access_revoked", "authentication_required":
			return true
		}
		return false
	}
	if session = strings.TrimSpace(session); session != "" {
		return func(ctx context.Context) (string, bool) {
			req := q
			req.Action = "sessions"
			res := handle(ctx, req)
			if signedOut(res["outcome"]) {
				return "", true
			}
			if res["outcome"] != "sessions" {
				return "", false
			}
			var items []RuntimeResult
			switch list := res["sessions"].(type) {
			case []RuntimeResult:
				items = list
			case []any:
				for _, item := range list {
					if m, ok := item.(map[string]any); ok {
						items = append(items, RuntimeResult(m))
					}
				}
			}
			for _, item := range items {
				id, _ := item["sessionId"].(string)
				name, _ := item["session"].(string)
				if id != "" && (strings.EqualFold(id, session) || name == session) {
					return id, true
				}
			}
			return "", true
		}
	}
	return func(ctx context.Context) (string, bool) {
		exists, err := wrapRouteExists(ctx, q.Platform, q.Profile, q.Conversation)
		if err != nil {
			return "", false
		}
		if !exists {
			return "", true
		}
		req := q
		req.Action = "status"
		res := handle(ctx, req)
		if signedOut(res["outcome"]) {
			return "", true
		}
		if res["outcome"] != "status" {
			return "", false
		}
		sid, _ := res["sessionId"].(string)
		return strings.TrimSpace(sid), true
	}
}

// wrapRouteExists is a read-only local check that never creates a route row.
func wrapRouteExists(ctx context.Context, platform, profile, conversation string) (bool, error) {
	namespace, _ := json.Marshal([]string{platform, profile})
	db, err := OpenRoutes(ctx)
	if err != nil {
		return false, err
	}
	defer db.Close()
	var one int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM conversations WHERE namespace=? AND native=? LIMIT 1`, string(namespace), conversation).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// wrapTerminal serializes writes to the PTY master so keyboard chunks and injected voice lines
// never interleave inside one another.
type wrapTerminal struct {
	mu     sync.Mutex
	master *os.File
	closed bool
}

func (t *wrapTerminal) write(p []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return os.ErrClosed
	}
	_, err := t.master.Write(p)
	return err
}

// inject types text and then presses Enter. CR is what a real Enter key sends: the canonical
// line discipline maps it to NL via ICRNL and raw-mode TUIs recognize 0x0d as submit, whereas a
// bare NL only inserts a newline in many of them.
func (t *wrapTerminal) inject(text string, submitDelay time.Duration) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return os.ErrClosed
	}
	if _, err := t.master.Write([]byte(text)); err != nil {
		return err
	}
	if submitDelay > 0 {
		time.Sleep(submitDelay)
	}
	_, err := t.master.Write([]byte{'\r'})
	return err
}

func (t *wrapTerminal) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.closed {
		t.closed = true
		_ = t.master.Close()
	}
}

func wrapMasterFile(fd int, name string) *os.File {
	if wrapMasterNonblocking {
		_ = unix.SetNonblock(fd, true)
	}
	return os.NewFile(uintptr(fd), name)
}

func wrapTerminalFd(r io.Reader) (int, bool) {
	f, ok := r.(interface{ Fd() uintptr })
	if !ok {
		return -1, false
	}
	fd := int(f.Fd())
	if _, err := unix.IoctlGetTermios(fd, wrapIoctlGetTermios); err != nil {
		return -1, false
	}
	return fd, true
}

// wrapMakeRaw switches fd to raw mode like cfmakeraw and returns an idempotent restore.
func wrapMakeRaw(fd int) (func(), error) {
	saved, err := unix.IoctlGetTermios(fd, wrapIoctlGetTermios)
	if err != nil {
		return nil, err
	}
	raw := *saved
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Oflag &^= unix.OPOST
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, wrapIoctlSetTermios, &raw); err != nil {
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() { _ = unix.IoctlSetTermios(fd, wrapIoctlSetTermios, saved) })
	}, nil
}

// wrapSetWinsize uses SyscallConn because File.Fd would switch a polled master back to
// blocking mode, after which Close no longer interrupts the output reader.
func wrapSetWinsize(master *os.File, ws *unix.Winsize) {
	if raw, err := master.SyscallConn(); err == nil {
		_ = raw.Control(func(fd uintptr) { _ = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, ws) })
	}
}

func wrapSyncWinsize(from int, master *os.File) {
	if ws, err := unix.IoctlGetWinsize(from, unix.TIOCGWINSZ); err == nil && ws.Row > 0 && ws.Col > 0 {
		wrapSetWinsize(master, ws)
	}
}

func wrapExitCode(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				return 128 + int(ws.Signal()), nil
			}
			return ws.ExitStatus(), nil
		}
		return exitErr.ExitCode(), nil
	}
	return 1, err
}

// RunWrap runs opts.Command on a new pseudo-terminal until it exits and returns its exit status
// (128+N when killed by signal N). Canceling ctx hangs up the child and kills it after a grace
// period. The terminal mode of a TTY stdin is always restored before RunWrap returns.
func RunWrap(ctx context.Context, opts WrapOptions) (int, error) {
	if len(opts.Command) == 0 || opts.Command[0] == "" {
		return 2, errors.New("missing command to wrap")
	}
	env := opts.Env
	if env == nil {
		env, _, _ = WrapChildEnv(os.Environ())
	}
	var stdin io.Reader = os.Stdin
	if opts.Stdin != nil {
		stdin = opts.Stdin
	}
	var stdout io.Writer = os.Stdout
	if opts.Stdout != nil {
		stdout = opts.Stdout
	}
	path, err := exec.LookPath(opts.Command[0])
	if err != nil {
		return 127, err
	}

	master, slave, err := openWrapPTY()
	if err != nil {
		return 1, fmt.Errorf("allocate pseudo-terminal: %w", err)
	}
	stdinFd, stdinTTY := wrapTerminalFd(stdin)
	if stdinTTY {
		if saved, err := unix.IoctlGetTermios(stdinFd, wrapIoctlGetTermios); err == nil {
			_ = unix.IoctlSetTermios(int(slave.Fd()), wrapIoctlSetTermios, saved)
		}
		wrapSyncWinsize(stdinFd, master)
	} else {
		wrapSetWinsize(master, &unix.Winsize{Row: 24, Col: 80})
	}

	cmd := &exec.Cmd{Path: path, Args: opts.Command, Env: env, Dir: opts.Dir, Stdin: slave, Stdout: slave, Stderr: slave}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		_ = master.Close()
		return 126, err
	}
	_ = slave.Close()
	term := &wrapTerminal{master: master}
	defer term.close()

	if stdinTTY {
		if restore, err := wrapMakeRaw(stdinFd); err == nil {
			defer restore()
		}
	}

	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		buf := make([]byte, 32*1024)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				if _, werr := stdout.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return // EIO once the last slave descriptor is closed.
			}
		}
	}()
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := stdin.Read(buf)
			if n > 0 && term.write(buf[:n]) != nil {
				return
			}
			if err != nil {
				return // Stdin EOF must not end the child: voice input keeps working.
			}
		}
	}()

	waitDone := make(chan struct{})
	if stdinTTY {
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for {
				select {
				case <-winch:
					wrapSyncWinsize(stdinFd, master)
				case <-waitDone:
					return
				}
			}
		}()
	}
	pid := cmd.Process.Pid
	if opts.ForwardSignals {
		sigs := make(chan os.Signal, 4)
		signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
		defer signal.Stop(sigs)
		go func() {
			for {
				select {
				case s := <-sigs:
					if sig, ok := s.(syscall.Signal); ok {
						_ = syscall.Kill(-pid, sig)
					}
				case <-waitDone:
					return
				}
			}
		}()
	}
	go func() {
		select {
		case <-ctx.Done():
			_ = syscall.Kill(-pid, syscall.SIGHUP)
			select {
			case <-waitDone:
			case <-time.After(wrapKillGrace):
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		case <-waitDone:
		}
	}()

	voiceCtx, stopVoice := context.WithCancel(ctx)
	voiceDone := make(chan struct{})
	go func() {
		defer close(voiceDone)
		superviseWrapVoice(voiceCtx, opts, term)
	}()

	waitErr := cmd.Wait()
	close(waitDone)
	stopVoice()
	select {
	case <-outDone:
	case <-time.After(wrapOutputDrainTimeout): // A background grandchild still holds the PTY.
	}
	select {
	case <-voiceDone:
	case <-time.After(wrapVoiceStopTimeout):
	}
	return wrapExitCode(waitErr)
}

// superviseWrapVoice keeps exactly one voice listener attached to the session of the wrapped
// conversation, starting it once the conversation is bound and following later rebinding.
func superviseWrapVoice(ctx context.Context, opts WrapOptions, term *wrapTerminal) {
	listen := opts.Listen
	if listen == nil {
		listen = ListenVoiceTurnsCLI
	}
	submitDelay := opts.SubmitDelay
	if submitDelay == 0 {
		submitDelay = wrapDefaultSubmitDelay
	}
	var current string
	var stop func()
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	start := func(sid string) {
		lctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = listen(lctx, sid, func(turn CLIVoiceTurn) error {
				if turn.Outcome != "voice_turn" || turn.SessionID != "" && !strings.EqualFold(turn.SessionID, sid) {
					return nil
				}
				if text := FormatWrapVoiceInput(turn); text != "" {
					_ = term.inject(text, submitDelay)
				}
				return nil
			})
		}()
		current, stop = sid, func() { cancel(); <-done }
	}

	if pinned := strings.ToLower(strings.TrimSpace(opts.SessionID)); pinned != "" || opts.ResolveSession == nil {
		if pinned != "" {
			start(pinned)
		}
		<-ctx.Done()
		return
	}
	interval := opts.ResolveInterval
	if interval <= 0 {
		interval = wrapDefaultResolveInterval
	}
	maxInterval := max(interval, wrapMaxResolveInterval)
	recheck := opts.RecheckInterval
	if recheck <= 0 {
		recheck = wrapDefaultRecheckInterval
	}
	for {
		sid, definitive := opts.ResolveSession(ctx)
		if ctx.Err() != nil {
			return
		}
		sid = strings.ToLower(strings.TrimSpace(sid))
		if definitive && sid != current {
			if stop != nil {
				stop()
				current, stop = "", nil
			}
			if sid != "" {
				start(sid)
			}
		}
		wait := recheck
		if current == "" {
			wait = interval
			interval = min(interval*5/4, maxInterval)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

const WrapUsage = "usage: nearic wrap [--session NAME_OR_ID] [--] COMMAND [ARGS...]"

func parseWrapArgs(args []string) (session string, command []string, err error) {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--":
			command = args[i+1:]
		case args[i] == "--session":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" || strings.HasPrefix(args[i+1], "--") {
				return "", nil, fmt.Errorf("missing value for --session")
			}
			i++
			session = strings.TrimSpace(args[i])
			continue
		case strings.HasPrefix(args[i], "-"):
			return "", nil, fmt.Errorf(WrapUsage)
		default:
			command = args[i:]
		}
		break
	}
	if len(command) == 0 {
		return "", nil, fmt.Errorf(WrapUsage)
	}
	return session, command, nil
}

// RunWrapCLI shares argument parsing, session selection and child exit codes
// between the standalone connector and the runtime.
func RunWrapCLI(ctx context.Context, args []string, serviceClient func(string) (*http.Client, error)) (int, error) {
	session, command, err := parseWrapArgs(args)
	if err != nil {
		return 2, err
	}
	env, profile, contextID := WrapChildEnv(os.Environ())
	if session != "" {
		env = append(env, "NEARIC_WRAPPED_SESSION="+session)
	}
	opts := WrapOptions{Command: command, Env: env, ForwardSignals: true}
	if IsSessionID(session) {
		opts.SessionID = session
	} else {
		rt, err := voiceCLIRuntime(serviceClient)
		if err != nil {
			return 1, err
		}
		opts.ResolveSession = NewWrapSessionResolver(profile, contextID, session, rt.Handle)
	}
	// RunWrap relays signals to the child process group.
	return RunWrap(context.WithoutCancel(ctx), opts)
}
