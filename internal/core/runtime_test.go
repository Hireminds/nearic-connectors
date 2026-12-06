package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type runtimeFixture struct {
	checkDelay time.Duration
	sync.Mutex
	reset, offline, dropBefore, missing, expireCancel, loseCancel, loseExchange bool
	firstID                                                                     string
	origin                                                                      string
	starts, exchanges, cancels, pings, reads, uses                              int
	denied, revoked, losePing, loseRefresh                                      bool
	grant, rotation, device                                                     string
	devices                                                                     int
	channels                                                                    map[string]string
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
		if len(r.PostForm) != 6 || r.FormValue("scope") != runtimeScope || r.Header.Get("Authorization") != "Bearer "+r.FormValue("installation_key_fingerprint") {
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
	case "/connector/v1/account":
		if f.revoked {
			write(403, outcome("access_revoked"))
			return
		}
		if r.Header.Get("Authorization") != "Bearer private-access" {
			write(403, outcome("access_denied"))
			return
		}
		write(200, map[string]any{"outcome": "ok", "profileShared": true, "email": "owner@example.org", "displayName": nil, "ignored": "private-token"})
	case channelCheckPath:
		time.Sleep(f.checkDelay)
		if f.revoked {
			write(403, outcome("access_revoked"))
			return
		}
		var q struct{ ChannelKey, DeviceID, ChannelID string }
		json.NewDecoder(r.Body).Decode(&q)
		device := ChannelDevice{ID: f.device, Name: "Kitchen"}
		if q.ChannelID != "" {
			if f.reset || q.ChannelID != f.channels[q.ChannelKey+q.DeviceID] || q.DeviceID != device.ID {
				write(403, outcome("access_denied"))
				return
			}
			write(200, ChannelResult{Outcome: "connected", ChannelID: q.ChannelID, Device: &device})
			return
		}
		devices := []ChannelDevice{}
		if f.devices > 0 {
			devices = append(devices, device)
		}
		if f.devices > 1 {
			devices = append(devices, ChannelDevice{ID: NewOperationID(), Name: "Office"})
		}
		write(200, RuntimeResult{"outcome": "ok", "devices": devices})
	case ChannelUsePath:
		if f.revoked {
			write(403, outcome("access_revoked"))
			return
		}
		var q struct{ ChannelKey, DeviceID string }
		json.NewDecoder(r.Body).Decode(&q)
		f.uses++
		device := ChannelDevice{ID: f.device, Name: "Kitchen"}
		if f.devices == 0 {
			write(200, outcome("no_devices"))
			return
		}
		if f.devices > 1 && q.DeviceID == "" {
			write(200, ChannelResult{Outcome: "selection_required", Devices: []ChannelDevice{device, {ID: NewOperationID(), Name: "Office"}}})
			return
		}
		if f.channels[q.ChannelKey+q.DeviceID] == "" {
			f.channels[q.ChannelKey+q.DeviceID] = NewOperationID()
		}
		write(200, ChannelResult{Outcome: "connected", Device: &device, ChannelID: f.channels[q.ChannelKey+q.DeviceID]})
	case "/connector/v1/operation":
		if f.revoked {
			write(403, outcome("access_revoked"))
			return
		}
		var q struct{ Operation, RequestID, ChannelID string }
		json.NewDecoder(r.Body).Decode(&q)
		reply := RuntimeResult{"requestId": q.RequestID, "channelId": q.ChannelID}
		switch q.Operation {
		case "get_status":
			f.pings++
			if f.dropBefore {
				f.firstID = q.RequestID
				f.dropBefore = false
				f.missing = true
				http.Error(w, "before acceptance", 503)
				return
			}
			if f.firstID != "" && q.RequestID != f.firstID {
				http.Error(w, "request changed", 400)
				return
			}
			f.missing = false
			if f.offline {
				reply["outcome"] = "device_unavailable"
				write(200, reply)
				return
			}
			if f.losePing {
				http.Error(w, "lost", 503)
				return
			}
			reply["outcome"] = "pending"
			reply["retryAfterMs"] = 1000
			write(202, reply)
		case "read_status_result":
			f.reads++
			if f.missing {
				write(404, outcome("request_not_found"))
				return
			}
			reply["outcome"] = "ok"
			reply["firmwareVersion"] = "fixture"
			reply["uptimeMs"] = 12
			write(200, reply)
		default:
			http.Error(w, "unexpected operation", 400)
		}
	default:
		http.NotFound(w, r)
	}
}

func newRuntimeFixture(t *testing.T) (*Runtime, *runtimeFixture) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := &runtimeFixture{device: NewOperationID(), grant: NewOperationID(), devices: 1, channels: map[string]string{}}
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
func TestRuntimeResumeAndIsolation(t *testing.T) {
	r, f := newRuntimeFixture(t)
	ctx := context.Background()
	a := RuntimeRequest{Platform: "codex", Profile: "one", Conversation: NewOperationID(), Action: "connect"}
	b := a
	b.Platform = "claude"
	call := func(q RuntimeRequest, want string) RuntimeResult {
		t.Helper()
		return expectRuntime(t, f.invoke(ctx, r, q), want)
	}
	missing := a
	missing.Conversation = ""
	call(missing, "context_unverified")
	pending := call(a, "authorization_pending")
	call(b, "authorization_pending")
	allowPoll(t, r)
	a.Action = "continue"
	b.Action = "continue"
	first := call(a, "connected")
	second := call(b, "connected")
	if first["channelId"] == second["channelId"] || f.starts != 1 || f.exchanges != 1 || f.pings != 0 {
		t.Fatal("unexpected route, consent or diagnostic")
	}
	b.RequestID = pending["requestId"].(string)
	call(b, "request_not_found")
	b.RequestID = ""
	a.Action = "ping"
	b.Action = "ping"
	f.losePing = true
	call(a, "temporarily_unavailable")
	f.losePing = false
	call(b, "pending")
	b.Action = "continue"
	a.Action = "continue"
	call(b, "ok")
	call(a, "ok")
	call(a, "ok")
	if f.pings != 2 || f.reads != 3 {
		t.Fatal("duplicate dispatch or missing read")
	}
	editProfile(t, r, func(p *runtimeProfile) { p.Expires = time.Time{} })
	f.loseRefresh = true
	call(a, "temporarily_unavailable")
	call(a, "ok")
	f.revoked = true
	call(a, "access_revoked")
	call(b, "access_revoked")
	f.revoked = false
	f.grant = NewOperationID()
	c := a
	c.Conversation = NewOperationID()
	c.Action = "connect"
	call(c, "authorization_pending")
	allowPoll(t, r)
	call(c, "connected")
	call(a, "access_revoked")
}

func TestRuntimeDecisions(t *testing.T) {
	for _, decision := range []string{"cancel", "deny", "expire", "choose", "empty"} {
		t.Run(decision, func(t *testing.T) {
			r, f := newRuntimeFixture(t)
			ctx := context.Background()
			q := RuntimeRequest{Platform: "codex", Profile: "one", Conversation: NewOperationID(), Action: "connect"}
			call := func(want string) { t.Helper(); expectRuntime(t, f.invoke(ctx, r, q), want) }
			call("authorization_pending")
			allowPoll(t, r)
			q.Action = "continue"
			switch decision {
			case "cancel":
				q.Action = "cancel"
				call("cancelled")
				q.Action = "continue"
				call("cancelled")
				if f.cancels != 1 {
					t.Fatal("missing service cancellation")
				}
			case "deny":
				f.denied = true
				call("access_denied")
				call("access_denied")
			case "expire":
				editProfile(t, r, func(p *runtimeProfile) { p.Pending.Prompt.ExpiresAt = time.Now().Add(-time.Minute) })
				call("authorization_expired")
			case "choose":
				f.devices = 2
				call("selection_required")
				q.DeviceID = f.device
				call("connected")
				return
			case "empty":
				f.devices = 0
				call("no_devices")
				return
			}
			if f.uses != 0 || f.pings != 0 {
				t.Fatal("terminal decision triggered a device operation")
			}
		})
	}
}

// Synchronize fixture configuration and counters with completed HTTP handlers.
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
	results := make(chan RuntimeResult, 2)
	f.Unlock()
	go func() { results <- r.Handle(ctx, a) }()
	go func() { results <- r.Handle(ctx, b) }()
	first, second := <-results, <-results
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
	expectRuntime(t, f.invoke(ctx, r, a), "cancelled")
	if f.uses != 1 {
		t.Fatal("cancelled operation resumed")
	}
}

func TestRuntimeReadOnlyAndRetry(t *testing.T) {
	for _, scenario := range []string{"reset", "offline-revoked", "selection-revoked", "lost-before", "accepted-missing", "deadline"} {
		t.Run(scenario, func(t *testing.T) {
			r, f := newRuntimeFixture(t)
			ctx := context.Background()
			q := RuntimeRequest{Platform: "codex", Profile: "one", Conversation: NewOperationID()}
			call := func(action, want string) RuntimeResult {
				t.Helper()
				q.Action = action
				return expectRuntime(t, f.invoke(ctx, r, q), want)
			}
			call("connect", "authorization_pending")
			allowPoll(t, r)
			call("continue", "connected")
			switch scenario {
			case "reset":
				f.reset = true
				call("continue", "access_denied")
				if f.uses != 1 {
					t.Fatal("read recreated channel")
				}
			case "offline-revoked":
				f.offline = true
				call("ping", "device_unavailable")
				f.revoked = true
				if call("continue", "access_revoked")["channelId"] != nil {
					t.Fatal("leaked channel")
				}
			case "selection-revoked":
				// Reproduce two saved routes. Neither cached device may be disclosed.
				db, err := OpenRoutes(ctx)
				if err != nil {
					t.Fatal(err)
				}
				_, err = db.Exec(`INSERT INTO channels SELECT channel_key,grant_id,?,?,? FROM channels LIMIT 1`, NewOperationID(), NewOperationID(), "Former BOX")
				db.Close()
				if err != nil {
					t.Fatal(err)
				}
				f.devices = 2
				f.revoked = true
				if call("connect", "access_revoked")["devices"] != nil {
					t.Fatal("leaked choices")
				}
			case "lost-before":
				f.dropBefore = true
				call("ping", "temporarily_unavailable")
				call("continue", "pending")
				call("continue", "ok")
				if f.pings != 2 {
					t.Fatal("unacknowledged request was not retried")
				}
			case "accepted-missing":
				call("ping", "pending")
				f.missing = true
				call("continue", "request_not_found")
				if f.pings != 1 {
					t.Fatal("reissued accepted request")
				}
			case "deadline":
				f.dropBefore = true
				call("ping", "temporarily_unavailable")
				expireAction(t, "RetryUntil")
				call("continue", "request_not_found")
				if f.pings != 1 {
					t.Fatal("dispatched after deadline")
				}
			}
		})
	}
}

func expireAction(t *testing.T, field string) {
	t.Helper()
	db, err := OpenRoutes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`UPDATE runtime_actions SET data=json_set(data,?,?) WHERE finished=0`, "$."+field, time.Now().Add(-24*time.Hour).UTC().Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeExpiredWaitersAndLostCancellation(t *testing.T) {
	r, f := newRuntimeFixture(t)
	ctx := context.Background()
	a := RuntimeRequest{Platform: "codex", Profile: "one", Conversation: NewOperationID(), Action: "connect"}
	b := a
	b.Conversation = NewOperationID()
	expectRuntime(t, f.invoke(ctx, r, a), "authorization_pending")
	expireAction(t, "Deadline")
	expectRuntime(t, f.invoke(ctx, r, b), "authorization_pending")
	f.loseCancel = true
	b.Action = "cancel"
	expectRuntime(t, f.invoke(ctx, r, b), "temporarily_unavailable")
	f.expireCancel = true
	a.Action = "connect"
	expectRuntime(t, f.invoke(ctx, r, a), "authorization_pending")
	b.Action = "continue"
	expectRuntime(t, f.invoke(ctx, r, b), "cancelled")
	if f.starts != 2 || f.cancels != 2 || f.exchanges != 0 || f.pings != 0 {
		t.Fatal("expired waiter retained or late grant consumed")
	}
}

func TestRuntimeNewConnectionAfterOwnershipChange(t *testing.T) {
	r, f := newRuntimeFixture(t)
	ctx := context.Background()
	q := RuntimeRequest{Platform: "codex", Profile: "one", Conversation: NewOperationID(), Action: "connect"}
	expectRuntime(t, f.invoke(ctx, r, q), "authorization_pending")
	allowPoll(t, r)
	old := expectRuntime(t, f.invoke(ctx, r, q), "connected")
	f.device = NewOperationID()
	expectRuntime(t, f.invoke(ctx, r, q), "access_denied")
	q.DeviceID = f.device
	next := expectRuntime(t, f.invoke(ctx, r, q), "connected")
	if old["channelId"] == next["channelId"] {
		t.Fatal("old channel moved to new BOX")
	}
	q.Action = "continue"
	q.DeviceID = ""
	q.RequestID = old["requestId"].(string)
	expectRuntime(t, f.invoke(ctx, r, q), "access_denied")
	if f.uses != 2 {
		t.Fatal("reopened operation created a channel")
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

func TestSetupWithoutConversationAndAccountRevocation(t *testing.T) {
	r, f := newRuntimeFixture(t)
	call := func(action, want string) RuntimeResult {
		return expectRuntime(t, f.invoke(context.Background(), r, RuntimeRequest{Action: action}), want)
	}
	if call("account", "account")["signedIn"] != false || f.starts != 0 {
		t.Fatal("account must not initiate login")
	}
	call("login", "authorization_pending")
	call("login", "authorization_pending")
	allowPoll(t, r)
	call("login", "authorized")
	a := call("account", "account")
	if a["signedIn"] != true || a["email"] != "owner@example.org" || a["displayName"] != nil {
		t.Fatal(a)
	}
	if f.starts != 1 || f.exchanges != 1 || f.uses != 0 || f.pings != 0 {
		t.Fatal("setup repeated or contacted a BOX")
	}
	f.revoked = true
	call("account", "access_revoked")
	if a = call("account", "account"); a["signedIn"] != false || a["email"] != nil {
		t.Fatal(a)
	}
}
