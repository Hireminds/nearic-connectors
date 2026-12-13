//go:build linux || darwin

package core

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// wrapHelperEnv turns a copy of this test binary into an interactive program on the wrapped PTY.
// It is passed only in the child environment, so it never affects other tests.
const wrapHelperEnv = "NEARIC_TEST_WRAP_HELPER"

func init() {
	switch os.Getenv(wrapHelperEnv) {
	case "cooked":
		os.Exit(runWrapCookedHelper())
	case "raw":
		os.Exit(runWrapRawHelper())
	}
}

func wrapHelperBanner() string {
	_, err := unix.IoctlGetTermios(0, wrapIoctlGetTermios)
	return fmt.Sprintf("wrapped=%s profile=%s ctx=%s tty=%v", os.Getenv("NEARIC_WRAPPED"), os.Getenv("NEARIC_CONTEXT_PROFILE"), os.Getenv("NEARIC_CONTEXT_ID"), err == nil)
}

// runWrapCookedHelper is a line-oriented REPL relying on the canonical line discipline.
func runWrapCookedHelper() int {
	fmt.Printf("READY %s\n", wrapHelperBanner())
	lines := bufio.NewScanner(os.Stdin)
	for lines.Scan() {
		if lines.Text() == "exit" {
			fmt.Println("BYE")
			return 7
		}
		fmt.Printf("GOT[%s]\n", lines.Text())
	}
	return 3
}

// runWrapRawHelper behaves like a raw-mode TUI (Ink, Bubbletea, prompt_toolkit): it reads bytes,
// submits on CR and treats LF as an inserted newline.
func runWrapRawHelper() int {
	restore, err := wrapMakeRaw(0)
	if err != nil {
		return 5
	}
	defer restore()
	fmt.Printf("READY-RAW %s\r\n", wrapHelperBanner())
	var line []byte
	buf := make([]byte, 1)
	for {
		if _, err := os.Stdin.Read(buf); err != nil {
			return 4
		}
		switch buf[0] {
		case '\r':
			if string(line) == "exit" {
				fmt.Print("BYE\r\n")
				return 9
			}
			fmt.Printf("RAWGOT[%s]\r\n", line)
			line = line[:0]
		case '\n':
			fmt.Print("LF-INSERTED\r\n")
		default:
			line = append(line, buf[0])
		}
	}
}

type wrapTestOutput struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *wrapTestOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *wrapTestOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

type wrapTestRun struct {
	out       *wrapTestOutput
	stdin     *io.PipeWriter
	contextID string
	code      chan int
}

func (r *wrapTestRun) waitOutput(t *testing.T, want string) {
	t.Helper()
	eventually(t, fmt.Sprintf("%q in wrapped output", want), func() bool { return strings.Contains(r.out.String(), want) })
}

func (r *wrapTestRun) waitExit(t *testing.T) int {
	t.Helper()
	select {
	case code := <-r.code:
		return code
	case <-time.After(10 * time.Second):
		t.Fatalf("wrapped command did not exit; output:\n%s", r.out.String())
		return -1
	}
}

func startTestWrap(t *testing.T, ctx context.Context, helper, ipcPath string, configure func(*WrapOptions)) *wrapTestRun {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env, profile, contextID := WrapChildEnv(append(os.Environ(), wrapHelperEnv+"="+helper))
	if profile != WrapContextProfile || !IsSessionID(contextID) {
		t.Fatalf("unexpected wrap context %q %q", profile, contextID)
	}
	stdinR, stdinW := io.Pipe()
	run := &wrapTestRun{out: &wrapTestOutput{}, stdin: stdinW, contextID: contextID, code: make(chan int, 1)}
	opts := WrapOptions{
		Command: []string{exe},
		Env:     env,
		Stdin:   stdinR,
		Stdout:  run.out,
		Listen: func(ctx context.Context, sessionID string, onTurn func(CLIVoiceTurn) error) error {
			return listenVoiceTurnsAt(ctx, ipcPath, sessionID, false, onTurn)
		},
		SubmitDelay: 20 * time.Millisecond,
	}
	if configure != nil {
		configure(&opts)
	}
	go func() {
		code, err := RunWrap(ctx, opts)
		if err != nil {
			t.Errorf("RunWrap: %v", err)
		}
		run.code <- code
	}()
	t.Cleanup(func() { _ = stdinW.Close() })
	return run
}

func TestWrapCookedReaderGetsKeyboardAndVoiceTurns(t *testing.T) {
	adapter, ipcPath := newTestCLIAdapter(t)
	sid := NewOperationID()
	run := startTestWrap(t, context.Background(), "cooked", ipcPath, func(o *WrapOptions) { o.SessionID = sid })

	run.waitOutput(t, "READY wrapped=1 profile=wrap ctx="+run.contextID+" tty=true")
	if _, err := run.stdin.Write([]byte("typed on keyboard\n")); err != nil {
		t.Fatal(err)
	}
	run.waitOutput(t, "GOT[typed on keyboard]")

	eventually(t, "wrap voice listener", func() bool { return adapter.HasActiveSubscriber(sid) })
	if status := deliverCLITurn(t, adapter, InboundVoiceTurn{TargetSessionID: sid, Transcript: "Привет\x03 из\x04 BOX\nвторая строка"}); status != DeliveryStartedIdle {
		t.Fatalf("attached wrapper must start the turn, got %q", status)
	}
	run.waitOutput(t, "GOT[Привет из BOX вторая строка]")

	deliverCLITurn(t, adapter, InboundVoiceTurn{TargetSessionID: sid, Transcript: "продолжай", InterruptedSpokenPrefix: "Сначала я", InterruptedPlayedMs: 1500})
	run.waitOutput(t, "GOT[[Предыдущий устный ответ был перебит владельцем после 1.5 с на словах: «Сначала я»] продолжай]")

	if _, err := run.stdin.Write([]byte("exit\n")); err != nil {
		t.Fatal(err)
	}
	if code := run.waitExit(t); code != 7 {
		t.Fatalf("expected the child's exit status 7, got %d; output:\n%s", code, run.out.String())
	}
	eventually(t, "listener detached after exit", func() bool { return !adapter.HasActiveSubscriber(sid) })
}

func TestWrapRawReaderSubmitsVoiceTurnWithCarriageReturn(t *testing.T) {
	adapter, ipcPath := newTestCLIAdapter(t)
	sid := NewOperationID()
	run := startTestWrap(t, context.Background(), "raw", ipcPath, func(o *WrapOptions) { o.SessionID = sid })

	run.waitOutput(t, "READY-RAW wrapped=1 profile=wrap ctx="+run.contextID+" tty=true")
	if _, err := run.stdin.Write([]byte("kbd\r")); err != nil {
		t.Fatal(err)
	}
	run.waitOutput(t, "RAWGOT[kbd]")

	eventually(t, "wrap voice listener", func() bool { return adapter.HasActiveSubscriber(sid) })
	deliverCLITurn(t, adapter, InboundVoiceTurn{TargetSessionID: sid, Transcript: "запусти тесты\r\nи доложи"})
	run.waitOutput(t, "RAWGOT[запусти тесты и доложи]")
	if strings.Contains(run.out.String(), "LF-INSERTED") {
		t.Fatalf("voice input must press Enter with CR, not LF; output:\n%s", run.out.String())
	}

	if _, err := run.stdin.Write([]byte("exit\r")); err != nil {
		t.Fatal(err)
	}
	if code := run.waitExit(t); code != 9 {
		t.Fatalf("expected exit status 9, got %d", code)
	}
}

func TestWrapConcurrentInstancesAreIsolatedBySession(t *testing.T) {
	adapter, ipcPath := newTestCLIAdapter(t)
	sidA, sidB := NewOperationID(), NewOperationID()
	a := startTestWrap(t, context.Background(), "cooked", ipcPath, func(o *WrapOptions) { o.SessionID = sidA })
	b := startTestWrap(t, context.Background(), "cooked", ipcPath, func(o *WrapOptions) { o.SessionID = sidB })
	if a.contextID == b.contextID {
		t.Fatal("each wrapper needs its own conversation context")
	}
	a.waitOutput(t, "READY wrapped=1 profile=wrap ctx="+a.contextID)
	b.waitOutput(t, "READY wrapped=1 profile=wrap ctx="+b.contextID)
	eventually(t, "both listeners", func() bool { return adapter.HasActiveSubscriber(sidA) && adapter.HasActiveSubscriber(sidB) })

	deliverCLITurn(t, adapter, InboundVoiceTurn{TargetSessionID: sidB, Transcript: "only for B"})
	b.waitOutput(t, "GOT[only for B]")
	deliverCLITurn(t, adapter, InboundVoiceTurn{TargetSessionID: sidA, Transcript: "only for A"})
	a.waitOutput(t, "GOT[only for A]")
	if strings.Contains(a.out.String(), "only for B") || strings.Contains(b.out.String(), "only for A") {
		t.Fatalf("voice input crossed terminals:\nA:\n%s\nB:\n%s", a.out.String(), b.out.String())
	}

	for _, run := range []*wrapTestRun{a, b} {
		_, _ = run.stdin.Write([]byte("exit\n"))
		if code := run.waitExit(t); code != 7 {
			t.Fatalf("expected exit status 7, got %d", code)
		}
	}
}

func TestWrapAttachesWhenConversationConnectsLaterAndFollowsRebinding(t *testing.T) {
	adapter, ipcPath := newTestCLIAdapter(t)
	first, second := NewOperationID(), NewOperationID()
	var bound atomic.Value
	bound.Store("")
	run := startTestWrap(t, context.Background(), "cooked", ipcPath, func(o *WrapOptions) {
		o.ResolveInterval = 20 * time.Millisecond
		o.RecheckInterval = 20 * time.Millisecond
		o.ResolveSession = func(context.Context) (string, bool) { return bound.Load().(string), true }
	})
	run.waitOutput(t, "READY wrapped=1")
	time.Sleep(100 * time.Millisecond)
	if adapter.HasActiveSubscriber(first) {
		t.Fatal("an unbound wrapper must not listen yet")
	}

	bound.Store(first) // `nearic connect` ran inside the wrapped command.
	eventually(t, "listener after connect", func() bool { return adapter.HasActiveSubscriber(first) })
	deliverCLITurn(t, adapter, InboundVoiceTurn{TargetSessionID: first, Transcript: "after connect"})
	run.waitOutput(t, "GOT[after connect]")

	bound.Store(second)
	eventually(t, "listener follows rebinding", func() bool {
		return adapter.HasActiveSubscriber(second) && !adapter.HasActiveSubscriber(first)
	})
	deliverCLITurn(t, adapter, InboundVoiceTurn{TargetSessionID: second, Transcript: "after rebinding"})
	run.waitOutput(t, "GOT[after rebinding]")

	bound.Store("")
	eventually(t, "listener stops after disconnect", func() bool { return !adapter.HasActiveSubscriber(second) })
	_, _ = run.stdin.Write([]byte("exit\n"))
	if code := run.waitExit(t); code != 7 {
		t.Fatalf("expected exit status 7, got %d", code)
	}
}

func TestWrapCancelHangsUpChild(t *testing.T) {
	_, ipcPath := newTestCLIAdapter(t)
	ctx, cancel := context.WithCancel(context.Background())
	run := startTestWrap(t, ctx, "cooked", ipcPath, nil)
	run.waitOutput(t, "READY")
	cancel()
	if code := run.waitExit(t); code != 128+int(unix.SIGHUP) {
		t.Fatalf("expected 128+SIGHUP, got %d", code)
	}
}

func TestWrapMissingCommand(t *testing.T) {
	if code, err := RunWrap(context.Background(), WrapOptions{Command: []string{"nearic-test-no-such-command"}}); code != 127 || err == nil {
		t.Fatalf("expected 127 for a missing command, got %d %v", code, err)
	}
}

func TestWrapChildEnvIsolatesConversation(t *testing.T) {
	get := func(env []string, key string) string {
		for _, kv := range env {
			if k, v, ok := strings.Cut(kv, "="); ok && k == key {
				return v
			}
		}
		return ""
	}
	env, profile, id := WrapChildEnv([]string{"PATH=/bin", "NEARIC_CONTEXT_ID=stale"})
	if profile != WrapContextProfile || !IsSessionID(id) || get(env, "NEARIC_WRAPPED") != "1" || get(env, "NEARIC_CONTEXT_ID") != id || get(env, "PATH") != "/bin" {
		t.Fatalf("fresh context: %v %q %q", env, profile, id)
	}
	if strings.Count(strings.Join(env, "\n"), "NEARIC_CONTEXT_ID=") != 1 {
		t.Fatalf("duplicate context variable: %v", env)
	}
	_, again, otherID := WrapChildEnv([]string{"PATH=/bin"})
	if again != WrapContextProfile || otherID == id {
		t.Fatal("every wrapper needs a fresh context ID")
	}
	env, profile, id = WrapChildEnv([]string{"NEARIC_CONTEXT_PROFILE=agent", "NEARIC_CONTEXT_ID=chat-1"})
	if profile != "agent" || id != "chat-1" || get(env, "NEARIC_CONTEXT_PROFILE") != "agent" || get(env, "NEARIC_WRAPPED") != "1" {
		t.Fatalf("caller context must be preserved: %v", env)
	}
	_, profile, nestedID := WrapChildEnv(env)
	if profile != "agent" || nestedID != "chat-1" {
		t.Fatal("a caller context inside a wrapper stays the caller's")
	}
	outer, _, outerID := WrapChildEnv([]string{"PATH=/bin"})
	_, profile, innerID := WrapChildEnv(outer)
	if profile != WrapContextProfile || innerID == outerID {
		t.Fatal("a nested wrapper must not share the outer wrapper's conversation")
	}
}

func TestFormatWrapVoiceInputIsOneSafeLine(t *testing.T) {
	for _, tc := range []struct {
		turn CLIVoiceTurn
		want string
	}{
		{CLIVoiceTurn{Transcript: "  привет \x1b[31mмир\x7f\r\n\tещё\x00 "}, "привет [31mмир ещё"},
		{CLIVoiceTurn{Transcript: "abc\u202edef\u2066"}, "abcdef"},
		{CLIVoiceTurn{Transcript: "дальше", InterruptedTruncated: true, InterruptedPlayedMs: 2000}, "[Предыдущий устный ответ был перебит владельцем после 2.0 с] дальше"},
		{CLIVoiceTurn{Transcript: "\x03\x04"}, ""},
	} {
		if got := FormatWrapVoiceInput(tc.turn); got != tc.want {
			t.Fatalf("FormatWrapVoiceInput(%q) = %q, want %q", tc.turn.Transcript, got, tc.want)
		}
	}
}

func TestWrapSessionResolverWaitsForLocalRouteThenFollowsStatus(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	contextID := NewOperationID()
	sid := NewOperationID()
	var calls []RuntimeRequest
	reply := RuntimeResult{"outcome": "status", "sessionId": sid}
	resolve := NewWrapSessionResolver(WrapContextProfile, contextID, "", func(_ context.Context, q RuntimeRequest) RuntimeResult {
		calls = append(calls, q)
		return reply
	})
	ctx := context.Background()
	if got, definitive := resolve(ctx); got != "" || !definitive || len(calls) != 0 {
		t.Fatalf("without a local route the resolver must stay offline: %q %v %d", got, definitive, len(calls))
	}

	db, err := OpenRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (RouteAddress{"https://example.org", "install", "fingerprint", `["portable","wrap"]`, contextID}).Key(ctx, db, true); err != nil {
		t.Fatal(err)
	}
	db.Close()

	if got, definitive := resolve(ctx); got != sid || !definitive || len(calls) != 1 {
		t.Fatalf("bound conversation: %q %v %d", got, definitive, len(calls))
	}
	if q := calls[0]; q.Action != "status" || q.Platform != "portable" || q.Profile != WrapContextProfile || q.Conversation != contextID {
		t.Fatalf("unexpected status request %+v", q)
	}
	reply = RuntimeResult{"outcome": "temporarily_unavailable"}
	if _, definitive := resolve(ctx); definitive {
		t.Fatal("an offline service must keep the current listener")
	}
	reply = RuntimeResult{"outcome": "access_revoked"}
	if got, definitive := resolve(ctx); got != "" || !definitive {
		t.Fatal("revoked access must detach voice input")
	}

	named := NewWrapSessionResolver(WrapContextProfile, contextID, "design", func(_ context.Context, q RuntimeRequest) RuntimeResult {
		if q.Action != "sessions" {
			t.Fatalf("unexpected action %q", q.Action)
		}
		return RuntimeResult{"outcome": "sessions", "sessions": []RuntimeResult{{"session": "docs", "sessionId": NewOperationID()}, {"session": "design", "sessionId": sid}}}
	})
	if got, definitive := named(ctx); got != sid || !definitive {
		t.Fatalf("named session: %q %v", got, definitive)
	}
}

func TestParseWrapArgs(t *testing.T) {
	for _, tc := range []struct {
		args    string
		session string
		command string
	}{
		{"aider", "", "aider"},
		{"-- aider --model x", "", "aider --model x"},
		{"--session design -- opencode", "design", "opencode"},
		{"--session design opencode --flag", "design", "opencode --flag"},
		{"bash -c --session", "", "bash -c --session"},
	} {
		session, command, err := parseWrapArgs(strings.Fields(tc.args))
		if err != nil || session != tc.session || !reflect.DeepEqual(command, strings.Fields(tc.command)) {
			t.Fatalf("%q: %q %q %v", tc.args, session, command, err)
		}
	}
	for _, args := range []string{"", "--", "--session", "--session x", "--session x --", "--unknown aider"} {
		if _, _, err := parseWrapArgs(strings.Fields(args)); err == nil {
			t.Fatalf("%q accepted", args)
		}
	}
}
