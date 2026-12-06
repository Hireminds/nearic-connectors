package core

import (
	"context"
	"os"
	"testing"
	"time"
)

type sessionTest struct {
	t *testing.T
	r *Runtime
	f *runtimeFixture
}

func scenario(t *testing.T) (sessionTest, RuntimeRequest, RuntimeRequest) {
	r, f := newRuntimeFixture(t)
	a := RuntimeRequest{Platform: "portable", Profile: "profile", Conversation: "a"}
	b := a
	b.Conversation = "b"
	return sessionTest{t, r, f}, a, b
}

func (x sessionTest) call(q RuntimeRequest, action, want string) RuntimeResult {
	x.t.Helper()
	q.Action = action
	return expectRuntime(x.t, x.f.invoke(context.Background(), x.r, q), want)
}

func (x sessionTest) enroll(q RuntimeRequest, name string) RuntimeResult {
	q.Session = name
	x.call(q, "connect", "authorization_pending")
	allowPoll(x.t, x.r)
	q.Session = ""
	return x.call(q, "continue", "connected")
}

func (x sessionTest) sql(query string, args ...any) {
	x.t.Helper()
	db, err := OpenRoutes(context.Background())
	if err != nil {
		x.t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(query, args...); err != nil {
		x.t.Fatal(err)
	}
}

func TestActiveSwitchAndLateRead(t *testing.T) {
	x, a, b := scenario(t)
	first := x.enroll(a, "design")
	pending := x.call(a, "ping", "pending")
	docs := a
	docs.Session = "docs"
	second := x.call(docs, "connect", "connected")
	if second["channelId"] == first["channelId"] {
		t.Fatal("sessions shared a channel")
	}
	if x.call(a, "connect", "connected")["channelId"] != second["channelId"] {
		t.Fatal("lost explicit choice")
	}
	if x.call(a, "ping", "pending")["channelId"] != second["channelId"] {
		t.Fatal("new ping resumed old work")
	}
	a.RequestID = pending["requestId"].(string)
	b.RequestID = a.RequestID
	x.call(b, "continue", "request_not_found")
	if x.call(a, "continue", "ok")["channelId"] != first["channelId"] {
		t.Fatal("late answer moved")
	}
	a.RequestID = ""
	list := x.call(a, "sessions", "sessions")["sessions"].([]RuntimeResult)
	if len(list) != 2 || list[0]["active"] != false || list[1]["active"] != true {
		t.Fatal(list)
	}
	state := x.call(a, "status", "status")
	if state["session"] != "docs" || state["inbound"] != "unsupported" || state["availability"] != "unknown" || state["deviceName"] != "Kitchen" || x.f.pings != 2 {
		t.Fatal(state)
	}
}

func TestExclusiveTransferRace(t *testing.T) {
	x, a, b := scenario(t)
	original := x.enroll(a, "design")
	c := b
	c.Conversation = "c"
	b.Session = "design"
	c.Session = "design"
	b.Transfer = x.call(b, "connect", "transfer_required")["transfer"].(string)
	c.Transfer = b.Transfer
	x.call(c, "connect", "request_conflict")
	c.Transfer = ""
	c.Transfer = x.call(c, "connect", "transfer_required")["transfer"].(string)
	b.Action = "connect"
	c.Action = "connect"
	results := make(chan RuntimeResult, 2)
	x.f.Unlock()
	for _, q := range []RuntimeRequest{b, c} {
		go func(q RuntimeRequest) { results <- x.r.Handle(context.Background(), q) }(q)
	}
	first, second := <-results, <-results
	x.f.Lock()
	if first["outcome"] != "connected" {
		first, second = second, first
	}
	if first["channelId"] != original["channelId"] || second["outcome"] != "request_conflict" {
		t.Fatal(first, second)
	}
	x.call(a, "ping", "connect_required")
	x.call(a, "continue", "connect_required")
	x.call(b, "connect", "request_conflict")
	x.call(c, "connect", "request_conflict")
}

func TestPendingChoiceCancelAndTransfer(t *testing.T) {
	x, a, b := scenario(t)
	x.enroll(a, "design")
	x.f.devices = 2
	other := a
	other.Session = "docs"
	x.call(other, "connect", "selection_required")
	if x.call(a, "cancel", "cancelled")["session"] != "design" {
		t.Fatal("cancel changed selection")
	}
	x.call(other, "connect", "selection_required")
	retry := b
	retry.Session = "docs"
	retry.DeviceID = x.f.device
	x.call(retry, "connect", "connected")
	a.DeviceID = x.f.device
	x.call(a, "continue", "request_conflict")
	a.DeviceID = ""
	if x.call(a, "status", "status")["session"] != "design" {
		t.Fatal("stale selection took session")
	}
	x.call(other, "connect", "transfer_required")
}

func TestDisconnectLogoutAndRevocation(t *testing.T) {
	x, a, b := scenario(t)
	first := x.enroll(a, "design")
	x.call(b, "connect", "connected")
	x.call(a, "disconnect", "disconnected")
	x.call(a, "ping", "connect_required")
	if state := x.call(a, "status", "status"); state["signedIn"] != true || state["session"] != nil {
		t.Fatal(state)
	}
	if x.call(b, "status", "status")["session"] == nil {
		t.Fatal("disconnect affected another caller")
	}
	var before runtimeProfile
	editProfile(t, x.r, func(p *runtimeProfile) { before = *p })
	x.call(RuntimeRequest{}, "logout", "logged_out")
	editProfile(t, x.r, func(p *runtimeProfile) {
		if p.ID == before.ID || p.KeyID == before.KeyID || p.Key.Equal(before.Key) || p.Token.GrantID != "" || p.Pending != nil {
			t.Fatal("logout retained installation credentials")
		}
	})
	old := a
	old.RequestID = first["requestId"].(string)
	x.call(old, "continue", "request_not_found")
	x.call(b, "ping", "authentication_required")
	if x.call(b, "status", "status")["signedIn"] != false {
		t.Fatal("still signed in")
	}
	x.f.grant = NewOperationID()
	if x.enroll(a, "design")["channelId"] == first["channelId"] {
		t.Fatal("another grant inherited channel")
	}
	x.f.revoked = true
	if x.call(a, "sessions", "access_revoked")["sessions"] != nil {
		t.Fatal("leaked revoked list")
	}
	x.call(a, "ping", "authentication_required")
}

func TestTemporaryShellRestore(t *testing.T) {
	x, a, b := scenario(t)
	for _, q := range []*RuntimeRequest{&a, &b} {
		q.Platform = "terminal"
		q.Profile = "shell"
		q.Conversation = NewOperationID()
		q.ShellPID = os.Getpid()
	}
	first := x.enroll(a, "")
	if x.call(a, "status", "status")["restore"] != "shell" {
		t.Fatal("shell advertised durable restore")
	}
	b.Session = first["session"].(string)
	x.call(b, "connect", "transfer_required")
	x.sql("UPDATE shells SET pid=2147483647 WHERE id=?", a.Conversation)
	x.call(a, "status", "context_unverified")
	if x.call(b, "connect", "connected")["channelId"] != first["channelId"] {
		t.Fatal("closed shell lost channel")
	}
	if len(x.call(RuntimeRequest{}, "sessions", "sessions")["sessions"].([]RuntimeResult)) != 1 {
		t.Fatal("session not discoverable")
	}
}

func TestLegacyMigration(t *testing.T) {
	x, a, _ := scenario(t)
	x.enroll(a, "")
	// Reconstruct the old layout: the native conversation key was itself
	// the service channel key, and there was no active-session table.
	var key, id string
	for pair, v := range x.f.channels {
		key = pair[:36]
		id = v
	}
	x.sql("DELETE FROM local_sessions")
	x.sql("DELETE FROM runtime_actions")
	x.sql("DELETE FROM conversations WHERE channel_key<>?", key)
	x.sql("UPDATE conversations SET namespace=?,native=?", `["portable","profile"]`, a.Conversation)
	x.sql("DELETE FROM session_migration")
	if x.call(a, "ping", "pending")["channelId"] != id {
		t.Fatal("migration changed channel")
	}
	x.call(a, "disconnect", "disconnected")
	x.call(a, "ping", "connect_required")
}

func TestProfileBoundaryAndNameValidation(t *testing.T) {
	x, a, b := scenario(t)
	original := x.enroll(a, "design")
	b.Profile = "other"
	if len(x.call(b, "sessions", "sessions")["sessions"].([]RuntimeResult)) != 0 {
		t.Fatal("cross-profile disclosure")
	}
	b.Session = "design"
	if x.call(b, "connect", "connected")["channelId"] == original["channelId"] {
		t.Fatal("cross-profile restore")
	}
	b.Session = "design\n"
	x.call(b, "connect", "invalid_request")
}

func TestTransferAfterSharedEnrollment(t *testing.T) {
	x, a, b := scenario(t)
	a.Session, b.Session = "design", "design"
	x.call(a, "connect", "authorization_pending")
	x.call(b, "connect", "authorization_pending")
	allowPoll(t, x.r)
	first := x.call(a, "connect", "connected")
	b.Transfer = x.call(b, "connect", "transfer_required")["transfer"].(string)
	replacement := b
	replacement.Session, replacement.Transfer = "docs", ""
	x.call(replacement, "connect", "connected")
	x.call(b, "connect", "request_conflict")
	b.Transfer = ""
	b.Transfer = x.call(b, "connect", "transfer_required")["transfer"].(string)
	if x.call(b, "connect", "connected")["channelId"] != first["channelId"] || x.f.exchanges != 1 {
		t.Fatal("lost grant or channel")
	}
}

func TestNoRedispatchAfterDisconnect(t *testing.T) {
	x, a, _ := scenario(t)
	x.enroll(a, "design")
	x.f.dropBefore = true
	x.call(a, "ping", "temporarily_unavailable")
	x.call(a, "disconnect", "disconnected")
	x.call(a, "continue", "request_not_found")
	if x.f.pings != 1 {
		t.Fatal("retried on disconnected channel")
	}
}

func TestNoRedispatchAfterTransfer(t *testing.T) {
	x, a, b := scenario(t)
	x.enroll(a, "design")
	x.f.dropBefore = true
	x.call(a, "ping", "temporarily_unavailable")
	b.Session = "design"
	b.Transfer = x.call(b, "connect", "transfer_required")["transfer"].(string)
	x.call(b, "connect", "connected")
	x.call(a, "continue", "request_not_found")
	if x.f.pings != 1 || x.f.reads != 1 {
		t.Fatal("expected historical read only")
	}
}

func TestLogoutDuringEnrollment(t *testing.T) {
	x, a, b := scenario(t)
	pending := x.call(a, "connect", "authorization_pending")
	x.call(RuntimeRequest{}, "logout", "logged_out")
	next := x.call(b, "connect", "authorization_pending")
	if next["installationId"] == pending["installationId"] || next["fingerprint"] == pending["fingerprint"] {
		t.Fatal("reused enrollment identity")
	}
	allowPoll(t, x.r)
	x.call(b, "continue", "connected")
	x.call(a, "continue", "request_not_found")
	x.call(a, "ping", "connect_required")
}

func TestResetCannotRecreateSavedChannel(t *testing.T) {
	x, a, _ := scenario(t)
	x.enroll(a, "design")
	x.f.reset = true
	x.call(a, "connect", "access_denied")
	x.call(a, "ping", "access_denied")
	if x.f.uses != 1 || x.f.pings != 0 {
		t.Fatal("recreated denied destination")
	}
}

func TestListDespiteRemovedActiveDevice(t *testing.T) {
	x, a, b := scenario(t)
	x.enroll(a, "design")
	x.f.device = NewOperationID()
	b.Session = "docs"
	x.call(b, "connect", "connected")
	x.call(a, "status", "access_denied")
	list := x.call(a, "sessions", "sessions")["sessions"].([]RuntimeResult)
	if len(list) != 1 || list[0]["session"] != "docs" || list[0]["active"] != false {
		t.Fatal(list)
	}
}

func TestDelayedCheckCannotCommitExpiredRestore(t *testing.T) {
	x, a, _ := scenario(t)
	x.enroll(a, "design")
	ctx := context.Background()
	db, err := OpenRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := runtimeSession{Runtime: x.r, db: db}
	if err = s.load(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := scanSession(db.QueryRow(selectSession + "WHERE l.name='design'"))
	if err != nil {
		t.Fatal(err)
	}
	x.f.checkDelay = 40 * time.Millisecond
	op := runtimeAction{ID: NewOperationID(), Route: before.Owner, Key: before.Key, Grant: s.p.Token.GrantID, Generation: before.Generation, Channel: before.Channel, Device: before.Device, Action: "connect", Deadline: time.Now().Add(20 * time.Millisecond)}
	x.f.Unlock()
	checked, err := s.check(ctx, &op)
	x.f.Lock()
	if err != nil || checked.Outcome != "connected" {
		t.Fatal(checked, err)
	}
	result, err := s.activate(ctx, &op, checked.Device)
	if err != nil {
		t.Fatal(err)
	}
	expectRuntime(t, result, "expired")
	after, err := s.active(before.Owner)
	if err != nil || before != after {
		t.Fatal("expired restore changed binding", err)
	}
}
