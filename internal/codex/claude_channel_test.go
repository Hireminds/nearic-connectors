package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/claude"
	"github.com/Hireminds/nearic-connectors/internal/core"
)

type stdioLine struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		Content string            `json:"content"`
		Meta    map[string]string `json:"meta"`
	} `json:"params"`
	Result json.RawMessage `json:"result"`
}

func TestInitializeKeepsCodexResultAndAdvertisesClaudeChannel(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("NEARIC_CLAUDE_CHANNEL", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	for _, tc := range []struct {
		client  string
		channel bool
	}{{"codex-mcp-client", false}, {"", false}, {"claude-code", true}} {
		host := claude.NewChannelServer()
		host.Dir = filepath.Join(t.TempDir(), "cc")
		// Claude Code's v2 runtime asks for 2026-07-28; a channel server must stay on the
		// earlier handshake to be registered.
		input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2026-07-28","clientInfo":{"name":"` + tc.client + `","version":"1"}}}`
		var out strings.Builder
		if err := ServeRuntimeWithChannel(context.Background(), strings.NewReader(input), &out, "fixture", nil, host); err != nil {
			t.Fatal(err)
		}
		var reply struct {
			Result struct {
				ProtocolVersion string
				Capabilities    map[string]json.RawMessage
				Instructions    string
			}
		}
		if err := json.Unmarshal([]byte(out.String()), &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Result.ProtocolVersion != "2025-11-25" {
			t.Fatalf("negotiated %q", reply.Result.ProtocolVersion)
		}
		experimental, has := reply.Result.Capabilities["experimental"]
		if has != tc.channel || (tc.channel && string(experimental) != `{"claude/channel":{}}`) || (reply.Result.Instructions != "") != tc.channel {
			t.Fatalf("client %q: capabilities %s instructions %q", tc.client, out.String(), reply.Result.Instructions)
		}
	}
}

// A live `nearic mcp` for Claude Code registers the conversation from nearic_use and
// writes channel notifications on stdout concurrently with tool replies without ever
// interleaving lines; the session's JSONL answer is spoken on the voice turn only.
func TestClaudeChannelLiveSessionEndToEnd(t *testing.T) {
	const conv = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	const session = "5d2f18a0-9e42-4c11-9d4e-0192837465ab"
	t.Setenv("CODEX_HOME", t.TempDir())
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("NEARIC_CLAUDE_CHANNEL", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	proj := filepath.Join(cfg, "projects", "-workspace-demo")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(proj, conv+".jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"assistant","uuid":"h","message":{"stop_reason":"end_turn","content":[{"type":"text","text":"старое"}]}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base, err := os.MkdirTemp("", "ncc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(base)
	dir := filepath.Join(base, "cc")

	host := claude.NewChannelServer()
	host.Dir = dir
	stdin, feed := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	var handled sync.WaitGroup
	served := make(chan error, 1)
	go func() {
		served <- ServeRuntimeWithChannel(context.Background(), stdin, stdoutW, "fixture", func(_ context.Context, q core.RuntimeRequest) core.RuntimeResult {
			handled.Add(1)
			defer handled.Done()
			time.Sleep(2 * time.Millisecond)
			if q.Platform != "claude" || q.Conversation != conv {
				return core.RuntimeResult{"outcome": "context_unverified"}
			}
			if q.Action == "ping" {
				return core.RuntimeResult{"outcome": "ok"}
			}
			return core.RuntimeResult{"outcome": "status", "sessionId": session}
		}, host)
		_ = stdoutW.Close()
	}()

	lines := make(chan stdioLine, 256)
	malformed := make(chan string, 1)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(stdoutR)
		scanner.Buffer(make([]byte, 4096), 1<<20)
		for scanner.Scan() {
			var l stdioLine
			if err := json.Unmarshal(scanner.Bytes(), &l); err != nil {
				select {
				case malformed <- scanner.Text():
				default:
				}
				continue
			}
			lines <- l
		}
	}()
	var feedMu sync.Mutex
	send := func(s string) {
		feedMu.Lock()
		defer feedMu.Unlock()
		if _, err := io.WriteString(feed, s+"\n"); err != nil {
			t.Error(err)
		}
	}
	ctxArg := `"nearicContext":{"source":"claude-code","sessionId":"` + conv + `"}`
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"claude-code","version":"2.1.300"}}}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"nearic_use","arguments":{` + ctxArg + `}}}`)
	waitFor := func(pred func(stdioLine) bool) stdioLine {
		t.Helper()
		timeout := time.After(10 * time.Second)
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					t.Fatal("stdout closed")
				}
				if pred(l) {
					return l
				}
			case <-timeout:
				t.Fatal("timed out waiting for stdout line")
			}
		}
	}
	waitFor(func(l stdioLine) bool { return string(l.ID) == "2" })
	if host.Conversation() != conv {
		t.Fatalf("channel not registered from nearic_use: %q", host.Conversation())
	}

	adapter := claude.NewVoiceAdapterWithDir(func(context.Context, string, string) (claude.StreamProcess, error) {
		t.Error("an open interactive session must not spawn claude --print --resume")
		return nil, io.ErrUnexpectedEOF
	})
	adapter.ConfigureChannel(dir, 2*time.Second, time.Minute)
	defer adapter.Close()
	target := core.BindingTarget{SessionID: session, ConversationID: conv, Platform: "claude"}
	passive := make(chan core.PassiveKeyboardEvent, 16)
	obsCtx, cancelObs := context.WithCancel(context.Background())
	defer cancelObs()
	adapter.SyncObservedBindings(obsCtx, []core.BindingTarget{target}, func(ev core.PassiveKeyboardEvent) { passive <- ev })

	const toolCalls, turns = 24, 6
	type voiceEvent struct{ turn, kind, text string }
	voice := make(chan voiceEvent, 64)
	statuses := make(chan core.VoiceDeliveryStatus, turns)
	var wg sync.WaitGroup
	for i := 0; i < toolCalls; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := "nearic_session_status"
			if i%2 == 0 {
				name = "nearic_status"
			}
			send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"%s","arguments":{%s}}}`, 100+i, name, ctxArg))
		}(i)
	}
	turnIDs := make([]string, turns)
	for i := 0; i < turns; i++ {
		turnIDs[i] = fmt.Sprintf("%08d-2222-4333-8444-555555555555", i+1)
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			st, err := adapter.DeliverTurn(context.Background(), target, core.InboundVoiceTurn{
				TurnID: id, TargetSessionID: session, Transcript: "Голосом: " + id, MidWorkPolicy: core.PolicyQueue,
			}, func(kind core.OutboundEventKind, text string) { voice <- voiceEvent{id, string(kind), text} })
			if err != nil {
				t.Errorf("deliver %s: %v", id, err)
			}
			statuses <- st
		}(turnIDs[i])
	}
	wg.Wait()
	close(statuses)
	for st := range statuses {
		if st != core.DeliveryStartedIdle && st != core.DeliveryQueued {
			t.Fatalf("unexpected status %s", st)
		}
	}
	replies, notes := 0, map[string]string{}
	for replies < toolCalls || len(notes) < turns {
		l := waitFor(func(stdioLine) bool { return true })
		switch {
		case l.Method == claude.ChannelNotificationMethod:
			if l.ID != nil || l.Params.Meta["input"] != "voice" || !strings.HasPrefix(l.Params.Content, "Голосом: ") {
				t.Fatalf("invalid channel notification %+v", l)
			}
			notes[l.Params.Meta["turn_id"]] = l.Params.Content
		case len(l.ID) > 0 && len(l.Result) > 0:
			replies++
		default:
			t.Fatalf("unexpected stdout line %+v", l)
		}
	}
	select {
	case bad := <-malformed:
		t.Fatalf("interleaved stdout line: %q", bad)
	default:
	}
	for _, id := range turnIDs {
		if notes[id] != "Голосом: "+id {
			t.Fatalf("missing notification for %s: %v", id, notes)
		}
	}

	// Claude Code answers the first delivered voice turn in its JSONL.
	answered := turnIDs[0]
	msg, _ := json.Marshal(map[string]any{"type": "user", "uuid": "v1", "message": map[string]any{"role": "user",
		"content": `<channel source="nearic" turn_id="` + answered + `" input="voice">` + notes[answered] + `</channel>`}})
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(string(msg) + "\n" +
		`{"type":"assistant","uuid":"v2","message":{"id":"m1","stop_reason":"tool_use","content":[{"type":"text","text":"Смотрю статус..."},{"type":"tool_use","id":"toolu_1"}]}}` + "\n" +
		`{"type":"user","uuid":"v3","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}` + "\n" +
		`{"type":"assistant","uuid":"v4","message":{"id":"m2","stop_reason":"end_turn","content":[{"type":"text","text":"Всё работает."}]}}` + "\n")
	_ = f.Close()
	want := []voiceEvent{{answered, "inter_tick_progress", "Смотрю статус..."}, {answered, "assistant_delta", "Всё работает."}, {answered, "turn_completed", "Всё работает."}}
	for _, w := range want {
		select {
		case got := <-voice:
			if got != w {
				t.Fatalf("voice event %+v, want %+v", got, w)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %+v", w)
		}
	}
	select {
	case ev := <-passive:
		t.Fatalf("voice turn duplicated as keyboard turn: %+v", ev)
	case <-time.After(400 * time.Millisecond):
	}

	_ = feed.Close()
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nearic mcp did not exit on stdin EOF")
	}
	handled.Wait()
	if adapter.HasLiveChannel(conv) {
		t.Fatal("channel still live after nearic mcp exit")
	}
}
