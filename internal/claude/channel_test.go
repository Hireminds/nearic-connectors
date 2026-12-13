package claude

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

const (
	testChannelConv    = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	testChannelSession = "5d2f18a0-9e42-4c11-9d4e-0192837465ab"
)

func shortChannelDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ncc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "cc")
}

type capturedNotify struct {
	mu     sync.Mutex
	params []ChannelNotificationParams
	got    chan ChannelNotificationParams
}

func newCapturedNotify() *capturedNotify {
	return &capturedNotify{got: make(chan ChannelNotificationParams, 16)}
}

func (c *capturedNotify) notify(method string, params any) error {
	if method != ChannelNotificationMethod {
		panic("unexpected method " + method)
	}
	p := params.(ChannelNotificationParams)
	c.mu.Lock()
	c.params = append(c.params, p)
	c.mu.Unlock()
	c.got <- p
	return nil
}

func startTestChannelServer(t *testing.T, dir, flag string, env map[string]string) (*ChannelServer, *capturedNotify) {
	t.Helper()
	s := NewChannelServer()
	s.Dir = dir
	s.WatchInterval = 50 * time.Millisecond
	s.getenv = func(k string) string { return env[k] }
	s.parentFlag = func() string { return flag }
	n := newCapturedNotify()
	caps, instructions := s.Initialize("claude-code", n.notify)
	if _, ok := caps[ChannelCapability]; !ok || instructions == "" {
		t.Fatalf("channel capability not advertised: %v %q", caps, instructions)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, n
}

func setupClaudeTranscript(t *testing.T, convID string) string {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	proj := filepath.Join(cfg, "projects", "-workspace-demo")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(proj, convID+".jsonl")
	old := `{"type":"assistant","uuid":"old","message":{"id":"m0","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"История"}]}}` + "\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendTranscript(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		if _, err := f.WriteString(l + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestClassifyChannelFlag(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, channelFlagUnknown},
		{[]string{"/usr/bin/node", "/x/server.js"}, channelFlagUnknown},
		{[]string{"/home/u/.local/bin/claude"}, channelFlagAbsent},
		{[]string{"claude", "--print", "--resume", testChannelConv}, channelFlagAbsent},
		{[]string{"claude", "--channels", "plugin:telegram@claude-plugins-official"}, channelFlagAbsent},
		{[]string{"claude", "--dangerously-load-development-channels", "plugin:nearic@nearic"}, channelFlagPresent},
		{[]string{"claude", "--channels=plugin:nearic@nearic"}, channelFlagPresent},
		{[]string{"node", "/opt/claude-code/cli.js", "--channels", "plugin:a@b", "server:nearic"}, channelFlagPresent},
	} {
		if got := classifyChannelFlag(tc.args); got != tc.want {
			t.Errorf("classifyChannelFlag(%q) = %s, want %s", tc.args, got, tc.want)
		}
	}
}

func TestChannelServerGatesClientsAndValidatesPushes(t *testing.T) {
	dir := shortChannelDir(t)
	s := NewChannelServer()
	s.Dir = dir
	s.getenv = func(string) string { return "" }
	s.parentFlag = func() string { return channelFlagUnknown }
	if caps, instr := s.Initialize("codex-mcp-client", func(string, any) error { return nil }); caps != nil || instr != "" {
		t.Fatalf("Codex client must not see the Claude channel: %v %q", caps, instr)
	}
	disabled := NewChannelServer()
	disabled.getenv = func(k string) string {
		if k == channelDisableEnv {
			return "off"
		}
		return ""
	}
	if caps, _ := disabled.Initialize("claude-code", func(string, any) error { return nil }); caps != nil {
		t.Fatal("headless worker MCP must not advertise the channel")
	}

	server, notes := startTestChannelServer(t, dir, channelFlagPresent, map[string]string{claudeSessionEnv: strings.ToUpper(testChannelConv)})
	if got := server.Conversation(); got != testChannelConv {
		t.Fatalf("env session not registered: %q", got)
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("channel dir not private: %v %v", info, err)
	}
	ep, err := dialChannel(dir, testChannelConv, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if ep.info.ChannelFlag != channelFlagPresent || ep.info.PID != os.Getpid() || ep.info.Nonce == "" {
		t.Fatalf("unexpected probe: %+v", ep.info)
	}
	if err := ep.push("привет", map[string]string{"bad-key": "x"}); err == nil {
		t.Fatal("non-identifier meta key accepted")
	}
	ep.convID = "11111111-2222-4333-8444-555555555555"
	if err := ep.push("привет", nil); err == nil {
		t.Fatal("push for another conversation accepted")
	}
	ep.convID = testChannelConv
	if err := ep.push("Статус сборки?", map[string]string{"turn_id": "t1", "input": "voice"}); err != nil {
		t.Fatal(err)
	}
	ep.close()
	if p := <-notes.got; p.Content != "Статус сборки?" || p.Meta["turn_id"] != "t1" {
		t.Fatalf("unexpected notification: %+v", p)
	}

	// /clear moves the channel to the new conversation and frees the old socket.
	const next = "99999999-8888-4777-8666-555555555555"
	server.ObserveConversation("claude", next)
	if _, err := os.Lstat(channelSocketPath(dir, testChannelConv)); !os.IsNotExist(err) {
		t.Fatalf("old socket not removed: %v", err)
	}
	if _, err := dialChannel(dir, next, time.Second); err != nil {
		t.Fatalf("new conversation not reachable: %v", err)
	}
	_ = server.Close()
	if _, err := os.Lstat(channelSocketPath(dir, next)); !os.IsNotExist(err) {
		t.Fatalf("socket left after close: %v", err)
	}
}

func TestChannelServerNewestProcessWinsAndReclaims(t *testing.T) {
	dir := shortChannelDir(t)
	env := map[string]string{claudeSessionEnv: testChannelConv}
	first, firstNotes := startTestChannelServer(t, dir, channelFlagPresent, env)
	second, secondNotes := startTestChannelServer(t, dir, channelFlagPresent, env)
	ep, err := dialChannel(dir, testChannelConv, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := ep.push("кому", nil); err != nil {
		t.Fatal(err)
	}
	ep.close()
	select {
	case <-secondNotes.got:
	case <-firstNotes.got:
		t.Fatal("stale process received the push")
	case <-time.After(2 * time.Second):
		t.Fatal("no push delivered")
	}
	_ = second.Close()
	deadline := time.Now().Add(3 * time.Second)
	for first.Conversation() == "" || !channelReachable(dir) {
		if time.Now().After(deadline) {
			t.Fatal("first process did not reclaim the channel")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func channelReachable(dir string) bool {
	ep, err := dialChannel(dir, testChannelConv, time.Second)
	if err != nil {
		return false
	}
	ep.close()
	return true
}

type spawnRecorder struct {
	mu       sync.Mutex
	count    int
	runtimes []*fakeClaudeStreamRuntime
	closed   chan struct{}
	pid      int
}

func (r *spawnRecorder) spawn(_ context.Context, _ string, _ string) (StreamProcess, error) {
	c1, c2 := net.Pipe()
	rt := newFakeClaudeStreamRuntime()
	r.mu.Lock()
	r.count++
	r.runtimes = append(r.runtimes, rt)
	closed := r.closed
	r.mu.Unlock()
	go func() {
		rt.serve(c2)
		if closed != nil {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}()
	return &pidProcess{Conn: c1, pid: r.pid}, nil
}

func (r *spawnRecorder) spawned() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

type pidProcess struct {
	net.Conn
	pid int
}

func (p *pidProcess) Pid() int { return p.pid }

type turnEvents struct {
	ch chan string
}

func newTurnEvents() *turnEvents { return &turnEvents{ch: make(chan string, 32)} }

func (e *turnEvents) sink(kind core.OutboundEventKind, text string) {
	e.ch <- string(kind) + ":" + text
}

func (e *turnEvents) next(t *testing.T) string {
	t.Helper()
	select {
	case ev := <-e.ch:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a voice turn event")
		return ""
	}
}

func testVoiceTurn(id, text string) core.InboundVoiceTurn {
	return core.InboundVoiceTurn{TurnID: id, TargetSessionID: testChannelSession, Transcript: text, MidWorkPolicy: core.PolicySteer}
}

func TestStaleChannelSocketFallsBackToResumeWorker(t *testing.T) {
	setupClaudeTranscript(t, testChannelConv)
	dir := shortChannelDir(t)
	if err := ensurePrivateChannelDir(dir); err != nil {
		t.Fatal(err)
	}
	path := channelSocketPath(dir, testChannelConv)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = ln.Close() // crashed `nearic mcp`: the socket file stays, nobody listens

	rec := &spawnRecorder{}
	adapter := NewVoiceAdapterWithDir(rec.spawn)
	adapter.ConfigureChannel(dir, time.Second, 300*time.Millisecond)
	defer adapter.Close()
	events := newTurnEvents()
	target := core.BindingTarget{SessionID: testChannelSession, ConversationID: testChannelConv}
	st, err := adapter.DeliverTurn(context.Background(), target, testVoiceTurn("11111111-2222-4333-8444-555555555555", "Статус?"), events.sink)
	if err != nil || st != core.DeliveryStartedIdle {
		t.Fatalf("fallback delivery: %v %v", st, err)
	}
	if ev := events.next(t); !strings.HasPrefix(ev, "assistant_delta:") {
		t.Fatalf("unexpected first event %q", ev)
	}
	if ev := events.next(t); ev != "turn_completed:Чистый ответ Claude без тегов." {
		t.Fatalf("unexpected completion %q", ev)
	}
	if rec.spawned() != 1 {
		t.Fatalf("expected one --resume worker, got %d", rec.spawned())
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("stale socket not unlinked: %v", err)
	}
}

func TestLiveChannelRetiresIdleWorkerAndRoutesJSONLToVoiceTurn(t *testing.T) {
	transcript := setupClaudeTranscript(t, testChannelConv)
	dir := shortChannelDir(t)
	rec := &spawnRecorder{closed: make(chan struct{}, 1)}
	adapter := NewVoiceAdapterWithDir(rec.spawn)
	adapter.ConfigureChannel(dir, time.Second, 3*time.Second)
	defer adapter.Close()
	target := core.BindingTarget{SessionID: testChannelSession, ConversationID: testChannelConv, Platform: "claude"}

	// The chat is closed: the turn runs in a headless --resume worker.
	first := newTurnEvents()
	if st, err := adapter.DeliverTurn(context.Background(), target, testVoiceTurn("11111111-2222-4333-8444-555555555555", "Статус?"), first.sink); err != nil || st != core.DeliveryStartedIdle {
		t.Fatalf("worker delivery: %v %v", st, err)
	}
	first.next(t)
	if ev := first.next(t); !strings.HasPrefix(ev, "turn_completed:") {
		t.Fatalf("worker turn incomplete: %q", ev)
	}

	// Keyboard turns are observed passively; voice-turn output must never appear there.
	passive := make(chan core.PassiveKeyboardEvent, 16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	adapter.SyncObservedBindings(ctx, []core.BindingTarget{target}, func(ev core.PassiveKeyboardEvent) { passive <- ev })
	time.Sleep(200 * time.Millisecond)

	// The user opens the chat interactively with the channel enabled.
	_, notes := startTestChannelServer(t, dir, channelFlagPresent, map[string]string{claudeSessionEnv: testChannelConv})
	voice := newTurnEvents()
	const turnID = "22222222-3333-4444-8555-666666666666"
	turn := testVoiceTurn(turnID, "Проверь сборку")
	turn.InterruptedSpokenPrefix = "Сборка идёт"
	turn.InterruptedPlayedMs = 1200
	st, err := adapter.DeliverTurn(context.Background(), target, turn, voice.sink)
	if err != nil || st != core.DeliveryStartedIdle {
		t.Fatalf("channel delivery: %v %v", st, err)
	}
	select {
	case <-rec.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("idle --resume worker was not closed when the live channel came online")
	}
	note := <-notes.got
	if note.Meta["turn_id"] != turnID || note.Meta["input"] != "voice" || note.Meta["barge_in"] != "true" ||
		!strings.Contains(note.Content, "Проверь сборку") || !strings.Contains(note.Content, "Сборка идёт") {
		t.Fatalf("unexpected channel notification: %+v", note)
	}
	if !adapter.HasLiveChannel(testChannelConv) {
		t.Fatal("live channel not reported")
	}
	if err := adapter.Prewarm(context.Background(), target); err != nil || rec.spawned() != 1 {
		t.Fatalf("prewarm spawned a competing worker: %v count=%d", err, rec.spawned())
	}

	// Claude Code records the channel message and answers in the session JSONL.
	channelMsg, _ := json.Marshal(map[string]any{
		"type": "user", "uuid": "c1",
		"message": map[string]any{"role": "user", "content": `<channel source="nearic" turn_id="` + turnID + `" input="voice">` + note.Content + `</channel>`},
	})
	appendTranscript(t, transcript,
		string(channelMsg),
		`{"type":"assistant","uuid":"c2","message":{"id":"m1","role":"assistant","stop_reason":"tool_use","content":[{"type":"text","text":"Запускаю сборку..."},{"type":"tool_use","id":"toolu_1"}]}}`,
		`{"type":"user","uuid":"c3","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}`,
		`{"type":"assistant","uuid":"c4","message":{"id":"m2","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Сборка зелёная."}]}}`,
	)
	if ev := voice.next(t); ev != "inter_tick_progress:Запускаю сборку..." {
		t.Fatalf("unexpected progress %q", ev)
	}
	if ev := voice.next(t); ev != "assistant_delta:Сборка зелёная." {
		t.Fatalf("unexpected delta %q", ev)
	}
	if ev := voice.next(t); ev != "turn_completed:Сборка зелёная." {
		t.Fatalf("unexpected completion %q", ev)
	}

	// A later keyboard turn is still observed passively.
	appendTranscript(t, transcript,
		`{"type":"user","uuid":"k1","message":{"role":"user","content":"а тесты?"}}`,
		`{"type":"assistant","uuid":"k2","message":{"id":"m3","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Тесты тоже зелёные."}]}}`,
	)
	var got []core.PassiveKeyboardEvent
	timeout := time.After(5 * time.Second)
	for len(got) < 2 {
		select {
		case ev := <-passive:
			got = append(got, ev)
		case <-timeout:
			t.Fatalf("keyboard turn not observed: %+v", got)
		}
	}
	for _, ev := range got {
		if ev.UserTranscript != "а тесты?" || strings.Contains(ev.Text, "Сборка") {
			t.Fatalf("voice turn output leaked as keyboard turn: %+v", got)
		}
	}
	select {
	case ev := <-voice.ch:
		t.Fatalf("keyboard turn leaked to the voice sink: %q", ev)
	case <-time.After(300 * time.Millisecond):
	}
	if rec.spawned() != 1 {
		t.Fatalf("unexpected extra --resume worker: %d", rec.spawned())
	}
}

func TestDeafChannelFallsBackOnceAndSkipsAbsentFlag(t *testing.T) {
	setupClaudeTranscript(t, testChannelConv)
	dir := shortChannelDir(t)
	rec := &spawnRecorder{}
	adapter := NewVoiceAdapterWithDir(rec.spawn)
	adapter.ConfigureChannel(dir, time.Second, 300*time.Millisecond)
	defer adapter.Close()
	target := core.BindingTarget{SessionID: testChannelSession, ConversationID: testChannelConv}

	// A session started without the channel flag drops notifications silently.
	server, notes := startTestChannelServer(t, dir, channelFlagUnknown, map[string]string{claudeSessionEnv: testChannelConv})
	events := newTurnEvents()
	st, err := adapter.DeliverTurn(context.Background(), target, testVoiceTurn("33333333-4444-4555-8666-777777777777", "Статус?"), events.sink)
	if err != nil || st != core.DeliveryStartedIdle {
		t.Fatalf("channel delivery: %v %v", st, err)
	}
	<-notes.got
	if ev := events.next(t); !strings.HasPrefix(ev, "assistant_delta:") {
		t.Fatalf("fallback did not run the turn: %q", ev)
	}
	if ev := events.next(t); !strings.HasPrefix(ev, "turn_completed:") {
		t.Fatalf("fallback incomplete: %q", ev)
	}
	if rec.spawned() != 1 {
		t.Fatalf("expected one fallback worker, got %d", rec.spawned())
	}
	// The same endpoint is now known to be deaf: next turn goes straight to the worker.
	second := newTurnEvents()
	if _, err := adapter.DeliverTurn(context.Background(), target, testVoiceTurn("44444444-5555-4666-8777-888888888888", "Ещё?"), second.sink); err != nil {
		t.Fatal(err)
	}
	second.next(t)
	select {
	case p := <-notes.got:
		t.Fatalf("deaf endpoint received another push: %+v", p)
	default:
	}
	_ = server.Close()

	// A parent Claude process started without --channels is skipped immediately.
	startTestChannelServer(t, dir, channelFlagAbsent, map[string]string{claudeSessionEnv: testChannelConv})
	if adapter.HasLiveChannel(testChannelConv) {
		t.Fatal("session without the channel flag reported live")
	}
}

func TestOwnWorkerChannelIsIgnored(t *testing.T) {
	setupClaudeTranscript(t, testChannelConv)
	dir := shortChannelDir(t)
	rec := &spawnRecorder{pid: os.Getppid()}
	adapter := NewVoiceAdapterWithDir(rec.spawn)
	adapter.ConfigureChannel(dir, time.Second, time.Second)
	defer adapter.Close()
	target := core.BindingTarget{SessionID: testChannelSession, ConversationID: testChannelConv}
	if err := adapter.Prewarm(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	// The worker's own `nearic mcp` (its parent is the worker) must never take the turn.
	_, notes := startTestChannelServer(t, dir, channelFlagUnknown, map[string]string{claudeSessionEnv: testChannelConv})
	events := newTurnEvents()
	if _, err := adapter.DeliverTurn(context.Background(), target, testVoiceTurn("55555555-6666-4777-8888-999999999999", "Статус?"), events.sink); err != nil {
		t.Fatal(err)
	}
	events.next(t)
	select {
	case p := <-notes.got:
		t.Fatalf("own worker channel received a push: %+v", p)
	default:
	}
	if rec.spawned() != 1 {
		t.Fatalf("unexpected worker count %d", rec.spawned())
	}
}

func TestResolveClaudeExecutablePrefersExplicitAndKnownLocations(t *testing.T) {
	if got := ResolveClaudeExecutable("/custom/claude"); got != "/custom/claude" {
		t.Fatalf("explicit path ignored: %q", got)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("NEARIC_CLAUDE_EXE", "")
	bin := filepath.Join(home, ".local", "bin", "claude")
	if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := ResolveClaudeExecutable(""); got != bin {
		t.Fatalf("~/.local/bin/claude not found: %q", got)
	}
	env := claudeChildEnv(bin)
	found := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") && strings.Contains(kv, filepath.Dir(bin)) {
			found = true
		}
	}
	if !found {
		t.Fatal("child PATH misses the Claude directory")
	}
}
