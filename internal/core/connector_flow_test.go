package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestConnectorBindingSwitchAndRevoke reproduces the connector's wire sequence
// with a scripted TLS peer. Service authorization is exercised separately.
func TestConnectorBindingSwitchAndRevoke(t *testing.T) {
	var fixtureID [16]byte
	if _, err := rand.Read(fixtureID[:]); err != nil {
		t.Fatal(err)
	}
	sourceA := BindingSource{Client: "codex", InstallationID: hex.EncodeToString(fixtureID[:]), ThreadID: "conversation-a"}
	sourceB := sourceA
	sourceB.ThreadID = "conversation-b"

	type exchange struct {
		operation, requestID string
		source               BindingSource
		code                 int
		reply                string
	}
	exchanges := []exchange{
		{"prepare_bind", "prepare-a", sourceA, 200, `{"outcome":"ok","requestId":"prepare-a","intentId":"intent-a","deviceId":"box-demo","expiresAt":"2030-01-01T00:05:00Z"}`},
		{"bind", "confirm-a", sourceA, 200, `{"outcome":"ok","requestId":"confirm-a","bindingId":"generation-a","deviceId":"box-demo","confirmedAt":"2030-01-01T00:01:00Z","retryUntil":"2030-01-02T00:01:00Z"}`},
		{"get_status", "status-a", sourceA, 202, `{"outcome":"pending","requestId":"status-a","retryAfterMs":1}`},
		{"read_status_result", "status-a", sourceA, 200, `{"outcome":"ok","requestId":"status-a","firmwareVersion":"0.1.0","uptimeMs":100}`},
		{"prepare_bind", "prepare-b", sourceB, 200, `{"outcome":"ok","requestId":"prepare-b","intentId":"intent-b","deviceId":"box-demo","expiresAt":"2030-01-01T00:10:00Z"}`},
		{"bind", "confirm-b", sourceB, 200, `{"outcome":"ok","requestId":"confirm-b","bindingId":"generation-b","deviceId":"box-demo","confirmedAt":"2030-01-01T00:06:00Z","retryUntil":"2030-01-02T00:06:00Z"}`},
		{"get_status", "status-b", sourceB, 202, `{"outcome":"pending","requestId":"status-b","retryAfterMs":1}`},
		{"read_status_result", "status-b", sourceB, 200, `{"outcome":"ok","requestId":"status-b","firmwareVersion":"0.1.0","uptimeMs":200}`},
		{"get_status", "fresh-a", sourceA, 200, `{"outcome":"binding_required"}`},
		{"read_status_result", "status-a", sourceA, 200, `{"outcome":"ok","requestId":"status-a","firmwareVersion":"0.1.0","uptimeMs":100}`},
		{"get_status", "fresh-b", sourceB, 403, `{"outcome":"access_revoked"}`},
		{"read_status_result", "status-b", sourceB, 403, `{"outcome":"access_revoked"}`},
	}

	var seen atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		index := int(seen.Add(1)) - 1
		var got bindingFixtureRequest
		if index >= len(exchanges) || r.Method != http.MethodPost ||
			json.NewDecoder(r.Body).Decode(&got) != nil {
			t.Error("unexpected HTTPS exchange")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		want := exchanges[index]
		if got.Operation != want.operation || got.RequestID != want.requestID || got.Source != want.source {
			t.Errorf("exchange %d did not preserve the expected operation and source", index+1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if want.operation == "prepare_bind" || want.operation == "bind" {
			expected := "null"
			if want.source == sourceB {
				expected = `"generation-a"`
			}
			if string(got.ExpectedBindingID) != expected {
				t.Errorf("exchange %d has an unexpected generation precondition", index+1)
			}
		}
		w.WriteHeader(want.code)
		_, _ = io.WriteString(w, want.reply)
	}))
	defer server.Close()
	t.Cleanup(func() {
		if count := int(seen.Load()); count != len(exchanges) {
			t.Errorf("exchanges = %d; want %d", count, len(exchanges))
		}
	})

	newRequest := func(ctx context.Context, body []byte) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodPost, server.URL, bytes.NewReader(body))
	}
	binding := NewBindingClient(server.Client(), func(ctx context.Context, value BindingRequest) (*http.Request, error) {
		body, err := value.Payload()
		if err != nil {
			return nil, err
		}
		return newRequest(ctx, body)
	})
	status := NewStatusTransport(server.Client())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	bind := func(source BindingSource, label, expected string) string {
		t.Helper()
		selected := BindingSelection{DeviceID: "box-demo", ExpectedBindingID: expected}
		prepared, err := binding.PrepareBinding(ctx, source, "prepare-"+label, selected)
		if err != nil || prepared.Outcome != BindingOK {
			t.Fatalf("prepare %s: outcome=%s, error=%v", label, prepared.Outcome, err)
		}
		_, applied, err := binding.ConfirmBinding(ctx, source, prepared.Intent, "confirm-"+label, true)
		if err != nil || applied.Outcome != BindingOK || applied.BindingID != "generation-"+label {
			t.Fatalf("bind %s: outcome=%s, error=%v", label, applied.Outcome, err)
		}
		return applied.BindingID
	}
	prepareStatus := func(source BindingSource, operation string) StatusReadRequest {
		return func(ctx context.Context, id string) (*http.Request, error) {
			body, err := json.Marshal(map[string]any{
				"operation": operation, "requestId": id, "deviceId": "box-demo", "context": source,
			})
			if err != nil {
				return nil, err
			}
			return newRequest(ctx, body)
		}
	}
	getStatus := func(source BindingSource, id string) StatusResult {
		t.Helper()
		req, err := prepareStatus(source, "get_status")(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		result, err := status.DoStatus(req, id)
		if err != nil {
			t.Fatalf("get status %s: %v", id, err)
		}
		return result
	}
	checkLive := func(source BindingSource, id string, uptime uint64) {
		t.Helper()
		result, err := status.WaitStatus(ctx, getStatus(source, id), prepareStatus(source, "read_status_result"))
		if err != nil || result.Outcome != StatusOK || result.UptimeMS != uptime {
			t.Fatalf("live status %s: outcome=%s, error=%v", id, result.Outcome, err)
		}
	}

	first := bind(sourceA, "a", "")
	checkLive(sourceA, "status-a", 100)
	bind(sourceB, "b", first)
	checkLive(sourceB, "status-b", 200)
	if result := getStatus(sourceA, "fresh-a"); result.Outcome != StatusBindingRequired || result.RequestID != "" {
		t.Fatalf("new operation from A: %+v", result)
	}
	old, err := status.ReadStatusResult(ctx, "status-a", prepareStatus(sourceA, "read_status_result"))
	if err != nil || old.Outcome != StatusOK || old.UptimeMS != 100 {
		t.Fatalf("saved result from A: outcome=%s, error=%v", old.Outcome, err)
	}
	if result := getStatus(sourceB, "fresh-b"); result.Outcome != StatusAccessRevoked {
		t.Fatalf("new operation after revoke: %+v", result)
	}
	revoked, err := status.ReadStatusResult(ctx, "status-b", prepareStatus(sourceB, "read_status_result"))
	if err != nil || revoked.Outcome != StatusAccessRevoked {
		t.Fatalf("result read after revoke: outcome=%s, error=%v", revoked.Outcome, err)
	}
}
