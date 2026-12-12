package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type runtimeFixture struct {
	sync.Mutex
	expireCancel, loseCancel, loseExchange, denied, loseRefresh bool
	origin, grant, rotation, device, upgrade                    string
	starts, exchanges, cancels, uses, pings                     int
	received                                                    []map[string]any
	reply                                                       func(map[string]any) (int, any)
}

func (f *runtimeFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()
	if r.Header.Get("Signature") == "" || r.Header.Get("Content-Digest") == "" {
		http.Error(w, "signature required", 403)
		return
	}
	write := func(code int, v any) { w.WriteHeader(code); json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/oauth/device/code":
		r.ParseForm()
		f.upgrade = r.FormValue("previous_grant_id")
		if r.FormValue("scope") != runtimeScope || r.Header.Get("Authorization") != "Bearer "+r.FormValue("installation_key_fingerprint") {
			http.Error(w, "bad proof", 400)
			return
		}
		f.starts++
		write(200, map[string]any{"device_code": "private-code", "user_code": "ABCD-1234", "verification_uri": f.origin + "/oauth/device", "verification_uri_complete": f.origin + "/oauth/device?user_code=ABCD-1234", "expires_in": 600, "interval": 5})
	case "/oauth/token":
		refresh := "private-refresh"
		switch r.FormValue("grant_type") {
		case "urn:nearic:grant-type:cancel_device_code":
			f.cancels++
			if f.loseCancel {
				f.loseCancel = false
				http.Error(w, "lost", 503)
				return
			}
			if f.expireCancel {
				write(400, map[string]string{"error": "expired_token"})
				return
			}
			write(200, outcome("cancelled"))
			return
		case "refresh_token":
			id := r.FormValue("request_id")
			if f.rotation != "" && f.rotation != id {
				http.Error(w, "rotation changed", 400)
				return
			}
			f.rotation = id
			if f.loseRefresh {
				f.loseRefresh = false
				http.Error(w, "retry", 503)
				return
			}
			refresh = "rotated-refresh"
		default:
			if f.denied {
				write(400, map[string]string{"error": "access_denied"})
				return
			}
			f.exchanges++
			if f.loseExchange {
				http.Error(w, "lost exchange", 503)
				return
			}
		}
		write(200, map[string]any{"grantId": f.grant, "token_type": "Bearer", "scope": runtimeScope, "access_token": "private-access", "refresh_token": refresh, "expires_in": 3600})
	case sessionPath:
		var q map[string]any
		if json.NewDecoder(r.Body).Decode(&q) != nil || r.Header.Get("Authorization") != "Bearer private-access" {
			http.Error(w, "invalid action", 400)
			return
		}
		f.received = append(f.received, q)
		if q["action"] == "ping" {
			f.pings++
		}
		if q["action"] == "connect" {
			f.uses++
		}
		if f.reply != nil {
			write(f.reply(q))
			return
		}
		switch q["action"] {
		case "connect":
			write(200, f.connected(q))
		case "status":
			write(200, RuntimeResult{"outcome": "status", "signedIn": true, "account": "fixture"})
		default:
			write(404, outcome("request_not_found"))
		}
	default:
		http.NotFound(w, r)
	}
}

func (f *runtimeFixture) connected(q map[string]any) RuntimeResult {
	return RuntimeResult{"outcome": "connected", "requestId": q["requestId"], "selectionKey": q["selectionKey"],
		"sessionId": NewOperationID(), "channelId": NewOperationID(), "device": ChannelDevice{ID: f.device, Name: "BOX"}}
}

func newRuntimeFixture(t *testing.T) (*Runtime, *runtimeFixture) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := &runtimeFixture{device: NewOperationID(), grant: NewOperationID()}
	server := httptest.NewTLSServer(f)
	t.Cleanup(server.Close)
	f.Lock()
	t.Cleanup(f.Unlock)
	f.origin = server.URL
	runtime, err := NewRuntime(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return runtime, f
}

func editProfile(t *testing.T, r *Runtime, edit func(*runtimeProfile)) {
	t.Helper()
	ctx := context.Background()
	db, err := OpenRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	session := runtimeSession{Runtime: r, db: db}
	if err = session.load(ctx); err != nil {
		t.Fatal(err)
	}
	edit(&session.p)
	if err = session.save(); err != nil {
		t.Fatal(err)
	}
}
func allowPoll(t *testing.T, r *Runtime) {
	editProfile(t, r, func(p *runtimeProfile) { p.Pending.Next = time.Time{} })
}
func expectRuntime(t *testing.T, result RuntimeResult, want string) RuntimeResult {
	t.Helper()
	data, _ := json.Marshal(result)
	if strings.Contains(string(data), "private-") {
		t.Fatal("private OAuth data escaped")
	}
	if result["outcome"] != want {
		t.Fatalf("got %s, want %s", data, want)
	}
	return result
}
func (f *runtimeFixture) invoke(ctx context.Context, r *Runtime, q RuntimeRequest) RuntimeResult {
	f.Unlock()
	defer f.Lock()
	return r.Handle(ctx, q)
}

func TestConcurrentRuntimeStartAndSharedCancellation(t *testing.T) {
	r, f := newRuntimeFixture(t)
	ctx := context.Background()
	a := RuntimeRequest{Platform: "codex", Profile: "one", Conversation: NewOperationID(), Action: "connect"}
	b := a
	b.Conversation = NewOperationID()
	one, two := make(chan RuntimeResult, 1), make(chan RuntimeResult, 1)
	f.Unlock()
	go func() { one <- r.Handle(ctx, a) }()
	go func() { two <- r.Handle(ctx, b) }()
	first, second := <-one, <-two
	f.Lock()
	expectRuntime(t, first, "authorization_pending")
	expectRuntime(t, second, "authorization_pending")
	if f.starts != 1 || first["requestId"] == second["requestId"] {
		t.Fatal("expected two operations sharing one login")
	}
	a.Action = "cancel"
	expectRuntime(t, f.invoke(ctx, r, a), "cancelled")
	if f.cancels != 0 {
		t.Fatal("cancelled another conversation's login")
	}
	allowPoll(t, r)
	b.Action = "continue"
	expectRuntime(t, f.invoke(ctx, r, b), "connected")
	a.Action = "continue"
	a.RequestID = first["requestId"].(string)
	expectRuntime(t, f.invoke(ctx, r, a), "cancelled")
	if f.uses != 1 {
		t.Fatal("cancelled operation resumed")
	}
}

func TestRuntimeExpiredWaitersAndLostCancellation(t *testing.T) {
	r, f := newRuntimeFixture(t)
	ctx := context.Background()
	a := RuntimeRequest{Platform: "codex", Profile: "one", Conversation: NewOperationID(), Action: "connect"}
	b := a
	b.Conversation = NewOperationID()
	expectRuntime(t, f.invoke(ctx, r, a), "authorization_pending")
	sessionTest{t, r, f}.sql("UPDATE session_attempts SET expires=0")
	bPrompt := expectRuntime(t, f.invoke(ctx, r, b), "authorization_pending")
	f.loseCancel = true
	b.Action = "cancel"
	expectRuntime(t, f.invoke(ctx, r, b), "temporarily_unavailable")
	f.expireCancel = true
	a.Action = "connect"
	expectRuntime(t, f.invoke(ctx, r, a), "authorization_pending")
	b.Action = "continue"
	b.RequestID = bPrompt["requestId"].(string)
	expectRuntime(t, f.invoke(ctx, r, b), "cancelled")
	if f.starts != 2 || f.cancels != 2 || f.exchanges != 0 || f.pings != 0 {
		t.Fatal("expired waiter retained or late grant consumed")
	}
}

func TestRuntimeLostExchangeAtExpiry(t *testing.T) {
	r, f := newRuntimeFixture(t)
	ctx := context.Background()
	q := RuntimeRequest{Platform: "codex", Profile: "one", Conversation: NewOperationID(), Action: "connect"}
	prompt := expectRuntime(t, f.invoke(ctx, r, q), "authorization_pending")
	allowPoll(t, r)
	f.loseExchange = true
	q.Action = "continue"
	expectRuntime(t, f.invoke(ctx, r, q), "temporarily_unavailable")
	editProfile(t, r, func(p *runtimeProfile) { p.Pending.Prompt.ExpiresAt = time.Now().Add(-time.Second) })
	for range 2 {
		notice := expectRuntime(t, f.invoke(ctx, r, q), "check_owner_access")
		if notice["fingerprint"] != prompt["fingerprint"] || !strings.Contains(notice["message"].(string), f.origin+"/oauth/device") {
			t.Fatal("missing grant recovery instructions")
		}
	}
	if f.exchanges != 1 || f.uses != 0 || f.pings != 0 {
		t.Fatal("expired operation escaped")
	}
}

func TestAutoOpenBrowserWindowRateLimitedOncePerCode(t *testing.T) {
	r, f := newRuntimeFixture(t)
	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "opened.log")
	opener := filepath.Join(tmp, "open-mock.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$1\" >> " + logFile + "\n"
	if err := os.WriteFile(opener, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("NEARIC_BROWSER_OPEN_CMD", opener)
	t.Setenv("CI", "")
	t.Setenv("NEARIC_NO_BROWSER", "")
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("SSH_CLIENT", "")
	t.Setenv("SSH_TTY", "")
	browserOpenSeen.Delete("ABCD-1234")

	ctx := context.Background()
	q := RuntimeRequest{Platform: "codex", Profile: "one", Conversation: NewOperationID(), Action: "connect"}
	first := expectRuntime(t, f.invoke(ctx, r, q), "authorization_pending")
	q.Action = "continue"
	q.RequestID = first["requestId"].(string)
	expectRuntime(t, f.invoke(ctx, r, q), "authorization_pending")

	deadline := time.Now().Add(2 * time.Second)
	var raw []byte
	for time.Now().Before(deadline) {
		var err error
		raw, err = os.ReadFile(logFile)
		if err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 || lines[0] != f.origin+"/oauth/device?user_code=ABCD-1234" {
		t.Fatalf("expected browser opened once with complete verificationUri, got %q", string(raw))
	}

	// Verify SSH/headless suppresses browser auto-open completely.
	t.Setenv("SSH_CONNECTION", "10.0.0.1 55555 10.0.0.2 22")
	browserOpenSeen.Delete("SSH-CODE")
	tryAutoOpenVerificationURI("https://nearic.ru/oauth/device?user_code=SSH-CODE", "SSH-CODE")
	time.Sleep(40 * time.Millisecond)
	rawAfter, _ := os.ReadFile(logFile)
	if string(rawAfter) != string(raw) {
		t.Fatalf("SSH session unexpectedly opened browser: %q", string(rawAfter))
	}
}
