package core

import (
	"context"
	"encoding/json"
	"strings"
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

func TestOnlyOpaqueContextSentAndNoLocalAssignment(t *testing.T) {
	x, a, b := scenario(t)
	a.Profile = "private-profile"
	a.Conversation = "private-chat"
	b.Profile = a.Profile
	x.call(a, "ping", "authentication_required")
	result := x.enroll(a, "local-name")
	if result["session"] != "local-name" || len(x.f.received) != 1 {
		t.Fatal("unexpected preflight or name")
	}
	q := x.f.received[0]
	raw, _ := json.Marshal(q)
	if strings.Contains(string(raw), "private-") || strings.Contains(string(raw), "local-name") || q["selectionKey"] == nil {
		t.Fatal("leaked source, address or name")
	}
	if r := x.call(a, "status", "status"); r["session"] != nil || r["account"] != "fixture" {
		t.Fatal("stale local destination")
	}
	x.call(b, "status", "status")
	b.Profile = "different"
	x.call(b, "status", "status")
	same, other, foreign := x.f.received[1], x.f.received[2], x.f.received[3]
	if same["sourceKey"] == nil || same["contextKey"] == nil || same["sourceKey"] != q["sourceKey"] || same["contextKey"] != q["contextKey"] || other["sourceKey"] != same["sourceKey"] || other["contextKey"] == same["contextKey"] || foreign["sourceKey"] == same["sourceKey"] {
		t.Fatal("unstable or aliased context")
	}
	x.call(RuntimeRequest{}, "status", "status")
	if x.f.received[4]["contextKey"] != nil || x.f.received[4]["sourceKey"] != nil {
		t.Fatal("invented account context")
	}
	if len(x.f.received) != 5 {
		t.Fatal("unexpected status preflight")
	}
}

func TestLostDispatchReadExactOperationAndNoRepeat(t *testing.T) {
	x, a, b := scenario(t)
	x.enroll(a, "")
	x.f.reply = func(q map[string]any) (int, any) { return 503, outcome("private-detail") }
	lost := x.call(a, "ping", "temporarily_unavailable")
	id := lost["requestId"].(string)
	x.f.reply = nil
	b.RequestID = id
	x.call(b, "continue", "request_not_found")
	x.call(a, "ping", "result_unknown")
	last := x.f.received[len(x.f.received)-1]
	if last["action"] != "continue" || last["requestId"] != id || x.f.pings != 1 {
		t.Fatal("retried dispatch or changed identity")
	}
	x.f.reply = func(q map[string]any) (int, any) {
		return 200, RuntimeResult{"outcome": "ok", "requestId": id, "channelId": NewOperationID(), "uptimeMs": 42, "firmwareVersion": "fixture", "secret": "private-token"}
	}
	a.RequestID = id
	x.call(a, "continue", "ok")
	if x.f.pings != 1 {
		t.Fatal("redispatched ping")
	}
}

func TestRotationRevocationLogoutAndScopedAliases(t *testing.T) {
	x, a, _ := scenario(t)
	x.enroll(a, "name")
	before := x.f.received[0]
	editProfile(t, x.r, func(p *runtimeProfile) { p.Expires = time.Time{} })
	x.f.loseRefresh = true
	x.call(a, "status", "temporarily_unavailable")
	x.call(a, "status", "status")
	if x.f.rotation == "" || x.f.received[1]["sourceKey"] != before["sourceKey"] {
		t.Fatal("rotation changed grant")
	}
	x.f.reply = func(map[string]any) (int, any) { return 403, outcome("access_revoked") }
	x.call(a, "ping", "access_revoked")
	x.call(a, "ping", "authentication_required")
	x.call(a, "logout", "logged_out")
	x.f.reply = nil
	x.f.grant = NewOperationID()
	x.enroll(a, "name")
	after := x.f.received[len(x.f.received)-1]
	if after["selectionKey"] == before["selectionKey"] || after["sourceKey"] == before["sourceKey"] || after["contextKey"] == before["contextKey"] {
		t.Fatal("leaked prior installation")
	}
}

func oldProfile(x sessionTest) {
	editProfile(x.t, x.r, func(p *runtimeProfile) {
		p.Token = DeviceAccessToken{Scope: oldScope, GrantID: x.f.grant, AccessToken: "old-access", RefreshToken: "old-refresh", TokenType: "Bearer"}
		p.Expires = time.Now().Add(time.Hour)
	})
}
func TestConsentAndIdempotentImport(t *testing.T) {
	x, a, b := scenario(t)
	oldProfile(x)
	x.call(a, "status", "upgrade_required")
	x.call(a, "connect", "authorization_pending")
	if x.f.upgrade != x.f.grant {
		t.Fatal("missing upgrade grant")
	}
	x.f.denied = true
	allowPoll(t, x.r)
	x.call(a, "continue", "access_denied")
	x.call(a, "status", "upgrade_required")
	x.f.denied = false
	x.call(a, "connect", "authorization_pending")
	x.call(b, "status", "upgrade_required")
	allowPoll(t, x.r)
	var original string
	x.f.reply = func(q map[string]any) (int, any) {
		if q["action"] != "import" {
			return 400, outcome("invalid_request")
		}
		data, _ := json.Marshal(q)
		original = string(data)
		return 503, outcome("unavailable")
	}
	x.call(a, "continue", "temporarily_unavailable")
	if original == "" || strings.Contains(original, "profile") {
		t.Fatal("missing or unsafe snapshot")
	}
	x.f.reply = func(q map[string]any) (int, any) {
		return 200, RuntimeResult{"outcome": "imported", "requestId": NewOperationID(), "snapshotVersion": 1}
	}
	x.call(a, "continue", "migration_review_required")
	x.f.reply = func(q map[string]any) (int, any) {
		if q["action"] == "connect" {
			return 200, x.f.connected(q)
		}
		return 200, RuntimeResult{"outcome": "imported", "requestId": q["requestId"], "snapshotVersion": 1}
	}
	x.call(a, "continue", "connected")
	if len(x.f.received) != 4 {
		t.Fatal("action escaped before acknowledgement")
	}
	for _, q := range x.f.received[:3] {
		data, _ := json.Marshal(q)
		if string(data) != original {
			t.Fatal("changed snapshot or requestId")
		}
	}
	x.f.reply = nil
	x.call(a, "status", "status")
	if len(x.f.received) != 5 {
		t.Fatal("import repeated after acknowledgement")
	}
}

func TestUnfinishedOldOperationBlocksOnlyItsOwnUpgrade(t *testing.T) {
	x, a, b := scenario(t)
	oldProfile(x)
	x.call(a, "status", "upgrade_required")
	x.sql("CREATE TABLE runtime_actions(id TEXT,route TEXT,data BLOB,finished INTEGER)")
	id := NewOperationID()
	data, _ := json.Marshal(RuntimeResult{"Action": "ping", "Sent": true, "Grant": x.f.grant})
	x.sql("INSERT INTO runtime_actions SELECT ?,channel_key,?,0 FROM conversations", id, data)
	x.sql("INSERT INTO runtime_actions SELECT ?,channel_key,?,0 FROM conversations", NewOperationID(), `{"Grant":"other"}`)
	x.call(b, "connect", "migration_action_required")
	b.RequestID = id
	x.call(b, "cancel", "upgrade_required")
	if x.f.starts != 0 || len(x.f.received) != 0 {
		t.Fatal("cross-context action or premature upgrade")
	}
	a.RequestID = id
	x.call(a, "cancel", "cancelled")
	b.RequestID = ""
	x.call(b, "connect", "authorization_pending")
}

func TestInvalidContextAndName(t *testing.T) {
	x, a, _ := scenario(t)
	x.call(RuntimeRequest{}, "ping", "context_unverified")
	a.Session = " bad"
	x.call(a, "connect", "invalid_request")
	a.Session = "name"
	x.call(a, "ping", "invalid_request")
	if x.f.starts != 0 {
		t.Fatal("started login without valid context")
	}
}

func TestUncorrelatedReplyKeepsRecoveryHandle(t *testing.T) {
	x, a, _ := scenario(t)
	x.enroll(a, "")
	x.f.reply = func(q map[string]any) (int, any) {
		resp := x.f.connected(q)
		resp["selectionKey"] = NewOperationID()
		return 200, resp
	}
	a.Session = "design"
	lost := x.call(a, "connect", "temporarily_unavailable")
	id, ok := lost["requestId"].(string)
	if !ok || id != x.f.received[1]["requestId"] {
		t.Fatal("lost recovery handle")
	}
	a.Session = ""
	a.RequestID = id
	x.f.reply = func(q map[string]any) (int, any) {
		return 200, RuntimeResult{"outcome": "cancelled", "requestId": NewOperationID()}
	}
	x.call(a, "continue", "temporarily_unavailable")
	x.f.reply = nil
	x.call(a, "continue", "result_unknown")
	if x.f.uses != 2 {
		t.Fatal("duplicated a connection attempt")
	}
}

func TestUncertainLegacyChoiceNeedsExplicitID(t *testing.T) {
	x, a, _ := scenario(t)
	oldProfile(x)
	x.call(a, "status", "upgrade_required")
	x.sql("CREATE TABLE runtime_actions(id TEXT,route TEXT,data BLOB,finished INTEGER)")
	for range 2 {
		data, _ := json.Marshal(RuntimeResult{"Action": "ping", "Grant": x.f.grant, "Sent": true})
		x.sql("INSERT INTO runtime_actions SELECT ?,channel_key,?,0 FROM conversations", NewOperationID(), data)
	}
	x.call(a, "cancel", "operation_required")
	x.call(a, "continue", "operation_required")
	x.call(a, "connect", "migration_action_required")
	if x.f.starts != 0 || len(x.f.received) != 0 {
		t.Fatal("ambiguous action was executed")
	}
}

func TestStatusCannotSupplyDestinationWithoutContext(t *testing.T) {
	x, a, _ := scenario(t)
	x.enroll(a, "")
	x.f.reply = func(map[string]any) (int, any) {
		return 200, RuntimeResult{"outcome": "status", "signedIn": true, "sessionId": NewOperationID()}
	}
	x.call(RuntimeRequest{}, "status", "temporarily_unavailable")
}

func TestCancelLastWaiterAndLogoutInvalidatePending(t *testing.T) {
	x, a, _ := scenario(t)
	first := x.call(a, "connect", "authorization_pending")
	x.call(a, "cancel", "cancelled")
	if x.f.cancels != 1 {
		t.Fatal("pending device code left alive")
	}
	next := x.call(a, "connect", "authorization_pending")
	if next["requestId"] == first["requestId"] {
		t.Fatal("reused cancelled request")
	}
	x.call(a, "logout", "logged_out")
	a.RequestID = next["requestId"].(string)
	x.call(a, "continue", "request_not_found")
	if x.f.exchanges != 0 || len(x.f.received) != 0 {
		t.Fatal("logged-out operation resumed")
	}
}

func TestUpgradeExcludesOtherGrantAndKeepsItsHistory(t *testing.T) {
	x, a, _ := scenario(t)
	oldProfile(x)
	x.call(a, "status", "upgrade_required")
	other := NewOperationID()
	x.sql("INSERT INTO conversations SELECT origin,installation,fingerprint,namespace,'other',? FROM conversations", other)
	x.sql("CREATE TABLE runtime_actions(id TEXT,route TEXT,data BLOB,finished INTEGER)")
	x.sql("INSERT INTO runtime_actions VALUES(?,?,?,1)", NewOperationID(), other, `{"Grant":"other","Action":"connect"}`)
	x.call(a, "connect", "authorization_pending")
	allowPoll(t, x.r)
	x.f.reply = func(q map[string]any) (int, any) {
		if q["action"] == "import" {
			return 200, RuntimeResult{"outcome": "imported", "requestId": q["requestId"], "snapshotVersion": 1}
		}
		return 200, x.f.connected(q)
	}
	x.call(a, "continue", "connected")
	raw, _ := json.Marshal(x.f.received[0])
	if strings.Contains(string(raw), other) {
		t.Fatal("import included address from unrelated grant")
	}
	db, err := OpenRoutes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err = db.QueryRow("SELECT count(*) FROM runtime_actions WHERE route=?", other).Scan(&count); err != nil || count != 1 {
		t.Fatal("unrelated history erased", err)
	}
}

func TestLostMoveChecksOriginalDeviceAndReturnsExactChoice(t *testing.T) {
	x, a, b := scenario(t)
	x.enroll(a, "desk")
	b.Session, b.DeviceID = "desk", x.f.device
	x.f.reply = func(map[string]any) (int, any) { return 503, outcome("lost") }
	id := x.call(b, "connect", "temporarily_unavailable")["requestId"].(string)
	transfer := NewOperationID()
	previous := x.f.received[0]["contextKey"]
	offered := NewOperationID()
	x.f.reply = func(q map[string]any) (int, any) {
		return 200, RuntimeResult{"outcome": "transfer_required", "requestId": q["requestId"],
			"sessionId": NewOperationID(), "selectionKey": x.f.received[0]["selectionKey"],
			"previousContextKey": previous, "deviceId": offered, "deviceName": "Kitchen", "device": ChannelDevice{ID: offered, Name: "Kitchen"},
			"transfer": transfer, "effect": "move_session"}
	}
	b.RequestID = id
	b.DeviceID, b.Session = "", ""
	x.call(b, "continue", "temporarily_unavailable")
	offered = x.f.device
	result := x.call(b, "continue", "transfer_required")
	if result["deviceId"] != offered || result["deviceName"] != "Kitchen" || result["session"] != "desk" || result["effect"] != "move_session" || result["transfer"] != transfer || result["previousContextKey"] != nil {
		t.Fatal("move was ambiguous or exposed another address")
	}
	if x.f.uses != 2 {
		t.Fatal("moved without approval")
	}
}

func TestUnknownReplyDoesNotHideAnotherPendingMove(t *testing.T) {
	x, a, _ := scenario(t)
	x.enroll(a, "")
	a.Session = "desk"
	x.f.reply = func(map[string]any) (int, any) { return 503, outcome("lost") }
	first := x.call(a, "connect", "temporarily_unavailable")["requestId"].(string)
	other := NewOperationID()
	x.f.reply = func(q map[string]any) (int, any) {
		if q["action"] != "continue" || q["deviceId"] != nil || q["requestId"] != nil {
			return 400, outcome("invalid_request")
		}
		return 200, RuntimeResult{"outcome": "operation_required", "operations": []pendingView{{first, "connect", "transfer_required"}, {other, "connect", "transfer_required"}}}
	}
	a.Session = ""
	for _, action := range []string{"continue", "cancel"} {
		result := x.call(a, action, "operation_required")
		choices := result["operations"].([]pendingView)
		if len(choices) != 2 || choices[0].RequestID != first || choices[1].RequestID != other {
			t.Fatal("hid a pending move")
		}
	}
}

func TestTransferRequiresConsistentDeviceAndEffect(t *testing.T) {
	x, a, _ := scenario(t)
	x.enroll(a, "")
	for _, field := range []string{"device", "deviceName", "deviceId", "effect"} {
		x.f.reply = func(q map[string]any) (int, any) {
			reply := RuntimeResult{"outcome": "transfer_required", "sessionId": NewOperationID(), "selectionKey": q["selectionKey"], "requestId": q["requestId"], "transfer": NewOperationID(), "deviceId": x.f.device, "deviceName": "BOX", "device": ChannelDevice{ID: x.f.device, Name: "BOX"}, "effect": "move_session"}
			delete(reply, field)
			return 200, reply
		}
		a.Session = "desk-" + field
		result := x.call(a, "connect", "temporarily_unavailable")
		if result["transfer"] != nil || result["requestId"] == nil {
			t.Fatal("offered a move without complete details")
		}
	}
}
