package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

var fixtureBindingSource = BindingSource{Client: "codex", InstallationID: "install-demo", ThreadID: "thread-a"}

func TestBindingReadsOriginalConfirmationAfterInterruptedResponse(t *testing.T) {
	var prepared, confirmed, reads atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := readBindingFixtureRequest(t, r)
		switch payload.Operation {
		case "prepare_bind":
			prepared.Add(1)
			if payload.RequestID != "prepare-1" ||
				payload.DeviceID != "box-demo" || string(payload.ExpectedBindingID) != `"binding-old"` {
				t.Errorf("unexpected preparation payload %+v", payload)
			}
			_, _ = io.WriteString(w, `{"requestId":"prepare-1","outcome":"ok","intentId":"intent-1","expiresAt":"2026-11-29T10:10:00Z","deviceId":"box-demo"}`)
		case "bind":
			confirmed.Add(1)
			if payload.IntentID != "intent-1" || payload.RequestID != "confirm-1" ||
				string(payload.ExpectedBindingID) != `"binding-old"` || payload.DeviceID != "" {
				t.Errorf("unexpected confirmation payload %+v", payload)
			}
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, `{"requestId":"confirm-1"`)
		case "read_bind_result":
			read := reads.Add(1)
			if payload.RequestID != "confirm-1" || payload.IntentID != "intent-1" || len(payload.ExpectedBindingID) != 0 ||
				r.Header.Get("X-Fixture-Proof") != fmt.Sprint(2+read) {
				t.Errorf("unexpected recovery payload %+v", payload)
			}
			if read == 1 {
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, `{"original":{"requestId":"confirm-1","outcome":"pending","retryAfterMs":1000}}`)
				return
			}
			_, _ = io.WriteString(w, `{
				"original":{"requestId":"confirm-1","outcome":"ok","bindingId":"binding-at-confirmation",
					"deviceId":"box-demo","confirmedAt":"2026-11-29T10:05:00Z","retryUntil":"2026-11-30T10:05:00Z"},
				"currentBindingId":"binding-after-switch"
			}`)
		default:
			t.Errorf("unexpected operation %s", payload.Operation)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := fixtureBindingClient(t, server)
	ctx := context.Background()
	selection := BindingSelection{DeviceID: "box-demo", ExpectedBindingID: "binding-old"}
	prepare, err := client.PrepareBinding(ctx, fixtureBindingSource, "prepare-1", selection)
	if err != nil || prepare.Outcome != BindingOK || prepare.Intent.ID() != "intent-1" ||
		prepare.Intent.DeviceID() != selection.DeviceID || prepare.Intent.Source() != fixtureBindingSource ||
		!prepare.Intent.ExpiresAt().Equal(time.Date(2026, 11, 29, 10, 10, 0, 0, time.UTC)) {
		t.Fatalf("PrepareBinding = %+v, %v; want the prepared intent", prepare, err)
	}
	attempt, _, err := client.ConfirmBinding(ctx, fixtureBindingSource, prepare.Intent, "confirm-1", true)
	if !errors.Is(err, io.ErrUnexpectedEOF) || attempt.RequestID() != "confirm-1" {
		t.Fatalf("ConfirmBinding = %+v, %v; want the original attempt and a transport error", attempt, err)
	}
	otherSource := fixtureBindingSource
	otherSource.ThreadID = "thread-b"
	if _, err := client.ReadBindingResult(ctx, otherSource, attempt); !errors.Is(err, ErrBindingContextMismatch) {
		t.Fatalf("read from another source returned %v", err)
	}
	result, err := client.ReadBindingResult(ctx, fixtureBindingSource, attempt)
	if err != nil || result.Outcome != BindingPending || result.RequestID != attempt.RequestID() || result.RetryAfterMS != 1000 {
		t.Fatalf("ReadBindingResult = %+v, %v; want pending", result, err)
	}
	result, err = client.ReadBindingResult(ctx, fixtureBindingSource, attempt)
	if err != nil || result.Outcome != BindingOK || result.BindingID != "binding-at-confirmation" ||
		result.CurrentBinding == nil || result.CurrentBinding.ID != "binding-after-switch" ||
		result.RequestID != attempt.RequestID() || result.RetryUntil.IsZero() {
		t.Fatalf("ReadBindingResult = %+v, %v; want separate original and current generations", result, err)
	}
	if prepared.Load() != 1 || confirmed.Load() != 1 || reads.Load() != 2 {
		t.Fatalf("prepare=%d, confirm=%d, read=%d; want 1, 1, 2", prepared.Load(), confirmed.Load(), reads.Load())
	}
}

func TestBindingRequiresApprovalAndOriginalSource(t *testing.T) {
	var exchanges atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchanges.Add(1)
		payload := readBindingFixtureRequest(t, r)
		if payload.Operation != "prepare_bind" || string(payload.ExpectedBindingID) != "null" {
			t.Errorf("expected a preparation with explicit null, got %s %+v", r.URL.Path, payload)
		}
		_, _ = io.WriteString(w, `{"requestId":"prepare-1","outcome":"ok","intentId":"intent-1","expiresAt":"2026-11-29T10:10:00Z","deviceId":"box-demo"}`)
	}))
	defer server.Close()

	client := fixtureBindingClient(t, server)
	ctx := context.Background()
	prepare, err := client.PrepareBinding(ctx, fixtureBindingSource, "prepare-1", BindingSelection{DeviceID: "box-demo"})
	if err != nil {
		t.Fatal(err)
	}
	other := fixtureBindingSource
	other.ThreadID = "thread-b"
	if _, _, err := client.ConfirmBinding(ctx, fixtureBindingSource, prepare.Intent, "confirm-1", false); !errors.Is(err, ErrBindingApprovalRequired) {
		t.Fatalf("unapproved confirmation returned %v", err)
	}
	if _, _, err := client.ConfirmBinding(ctx, other, prepare.Intent, "confirm-1", true); !errors.Is(err, ErrBindingContextMismatch) {
		t.Fatalf("confirmation from another source returned %v", err)
	}
	if _, err := client.CancelBinding(ctx, other, prepare.Intent, "cancel-1"); !errors.Is(err, ErrBindingContextMismatch) {
		t.Fatalf("cancellation from another source returned %v", err)
	}
	if _, _, err := client.ConfirmBinding(ctx, fixtureBindingSource, prepare.Intent, "prepare-1", true); !errors.Is(err, ErrInvalidBindingRequest) {
		t.Fatalf("confirmation reusing preparation ID returned %v", err)
	}
	if exchanges.Load() != 1 {
		t.Fatalf("requests sent = %d; want only preparation", exchanges.Load())
	}
}

func TestBindingReadResultWireContract(t *testing.T) {
	const confirmation = `"original":{"requestId":"confirm-1","outcome":"ok","deviceId":"box-demo","bindingId":"binding-first","confirmedAt":"2026-11-29T10:05:00Z","retryUntil":"2026-11-30T10:05:00Z"}`
	tests := []struct {
		name       string
		status     int
		reply      string
		outcome    BindingOutcome
		generation *BindingGeneration
	}{
		{"no current binding", http.StatusOK, `{` + confirmation + `,"currentBindingId":null}`, BindingOK, &BindingGeneration{}},
		{"missing current binding field", http.StatusOK, `{` + confirmation + `}`, "", nil},
		{"missing confirmation result", http.StatusNotFound, `{"outcome":"request_not_found"}`, BindingRequestNotFound, nil},
		{"not-found outcome with success status", http.StatusOK, `{"outcome":"request_not_found"}`, "", nil},
		{"cancelled confirmation", http.StatusOK, `{"original":{"requestId":"confirm-1","outcome":"confirmation_cancelled"}}`, BindingConfirmationCancelled, nil},
		{"revoked grant", http.StatusForbidden, `{"outcome":"access_revoked"}`, BindingAccessRevoked, nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				payload := readBindingFixtureRequest(t, r)
				if payload.Operation != "read_bind_result" || payload.RequestID != "confirm-1" ||
					payload.IntentID != "intent-1" || payload.DeviceID != "" || len(payload.ExpectedBindingID) != 0 {
					t.Errorf("unexpected read payload %+v", payload)
				}
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.reply)
			}))
			defer server.Close()

			attempt := BindingAttempt{requestID: "confirm-1", intent: BindingIntent{
				id: "intent-1", requestID: "prepare-1", source: fixtureBindingSource,
				selection: BindingSelection{DeviceID: "box-demo"},
			}}
			result, err := fixtureBindingClient(t, server).ReadBindingResult(context.Background(), fixtureBindingSource, attempt)
			if test.outcome == "" {
				if !errors.Is(err, ErrInvalidBindingResponse) {
					t.Fatalf("read error = %v; want invalid response", err)
				}
				return
			}
			if err != nil || result.Outcome != test.outcome || result.RequestID != attempt.RequestID() {
				t.Fatalf("read = %+v, %v; want %s for %s", result, err, test.outcome, attempt.RequestID())
			}
			if test.generation == nil && result.CurrentBinding != nil ||
				test.generation != nil && (result.CurrentBinding == nil || *result.CurrentBinding != *test.generation) {
				t.Fatalf("current generation = %+v; want %+v", result.CurrentBinding, test.generation)
			}
		})
	}
}

func TestBindingHandlesTypedOutcomes(t *testing.T) {
	tests := []struct {
		name      string
		cancel    bool
		status    int
		reply     string
		want      BindingOutcome
		bindingID string
		wantErr   error
	}{
		{"changed generation", false, http.StatusConflict,
			`{"requestId":"action-1","outcome":"binding_conflict"}`, BindingConflict, "", nil},
		{"changed request content", false, http.StatusConflict,
			`{"outcome":"request_conflict"}`, BindingRequestConflict, "", nil},
		{"expired", false, http.StatusConflict,
			`{"requestId":"action-1","outcome":"confirmation_expired"}`, BindingConfirmationExpired, "", nil},
		{"revoked", false, http.StatusForbidden,
			`{"outcome":"access_revoked"}`, BindingAccessRevoked, "", nil},
		{"cancelled", true, http.StatusOK,
			`{"requestId":"action-1","outcome":"confirmation_cancelled"}`, BindingConfirmationCancelled, "", nil},
		{"confirmation already committed", true, http.StatusOK,
			`{"requestId":"action-1","outcome":"ok","bindingId":"binding-first","deviceId":"box-demo","confirmedAt":"2026-11-29T10:05:00Z","retryUntil":"2026-11-30T10:05:00Z"}`,
			BindingOK, "binding-first", nil},
		{"wrong BOX", false, http.StatusOK,
			`{"requestId":"action-1","outcome":"ok","bindingId":"binding-first","deviceId":"box-other","confirmedAt":"2026-11-29T10:05:00Z","retryUntil":"2026-11-30T10:05:00Z"}`,
			"", "", ErrInvalidBindingResponse},
		{"wrong intent", false, http.StatusOK,
			`{"requestId":"action-1","outcome":"ok","bindingId":"binding-first","intentId":"other","deviceId":"box-demo","confirmedAt":"2026-11-29T10:05:00Z","retryUntil":"2026-11-30T10:05:00Z"}`,
			"", "", ErrInvalidBindingResponse},
		{"wrong request", false, http.StatusConflict,
			`{"requestId":"other","outcome":"binding_conflict"}`, "", "", ErrInvalidBindingResponse},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				payload := readBindingFixtureRequest(t, r)
				if payload.Operation == "prepare_bind" {
					_, _ = io.WriteString(w, `{"requestId":"prepare-1","outcome":"ok","intentId":"intent-1","expiresAt":"2026-11-29T10:10:00Z","deviceId":"box-demo"}`)
					return
				}
				wantOperation, wantGeneration := "bind", "null"
				if test.cancel {
					wantOperation, wantGeneration = "cancel_bind", ""
				}
				if payload.IntentID != "intent-1" || payload.RequestID != "action-1" ||
					payload.Operation != wantOperation || string(payload.ExpectedBindingID) != wantGeneration {
					t.Errorf("unexpected action payload %+v", payload)
				}
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.reply)
			}))
			defer server.Close()

			client := fixtureBindingClient(t, server)
			ctx := context.Background()
			preparation, err := client.PrepareBinding(ctx, fixtureBindingSource, "prepare-1", BindingSelection{DeviceID: "box-demo"})
			if err != nil || preparation.Outcome != BindingOK {
				t.Fatalf("PrepareBinding = %+v, %v; want success", preparation, err)
			}
			var result BindingResult
			if test.cancel {
				result, err = client.CancelBinding(ctx, fixtureBindingSource, preparation.Intent, "action-1")
			} else {
				_, result, err = client.ConfirmBinding(ctx, fixtureBindingSource, preparation.Intent, "action-1", true)
			}
			if !errors.Is(err, test.wantErr) || result.Outcome != test.want || result.BindingID != test.bindingID ||
				(test.wantErr == nil && result.RequestID != "action-1") {
				t.Fatalf("binding result = %+v, %v; want outcome %q, generation %q, error %v",
					result, err, test.want, test.bindingID, test.wantErr)
			}
		})
	}
}

func TestBindingHTTPSRespectsCancellation(t *testing.T) {
	started := make(chan struct{})
	stop := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(stop)

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cause := errors.New("fixture cancelled")
	go func() {
		select {
		case <-started:
			cancel(cause)
		case <-stop:
		}
	}()
	client := fixtureBindingClient(t, server)
	if _, err := client.PrepareBinding(ctx, fixtureBindingSource, "prepare-1", BindingSelection{DeviceID: "box-demo"}); !errors.Is(err, cause) {
		t.Fatalf("PrepareBinding error = %v; want cancellation cause", err)
	}
}

func TestBindingRejectsUnencryptedEndpoint(t *testing.T) {
	client := NewBindingClient(nil, func(ctx context.Context, _ BindingRequest) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:1", nil)
	})
	_, err := client.PrepareBinding(context.Background(), fixtureBindingSource, "prepare-1", BindingSelection{DeviceID: "box-demo"})
	if !errors.Is(err, ErrInvalidBindingRequest) {
		t.Fatalf("PrepareBinding error = %v; want invalid request", err)
	}
}

type bindingFixtureRequest struct {
	Operation         string          `json:"operation"`
	RequestID         string          `json:"requestId"`
	IntentID          string          `json:"intentId"`
	DeviceID          string          `json:"deviceId"`
	ExpectedBindingID json.RawMessage `json:"expectedBindingId"`
	Source            BindingSource   `json:"context"`
}

func readBindingFixtureRequest(t *testing.T, request *http.Request) bindingFixtureRequest {
	t.Helper()
	var payload bindingFixtureRequest
	if request.Method != http.MethodPost || request.URL.Path != "/connector/v1/operation" ||
		request.Header.Get("Content-Type") != "application/json" {
		t.Errorf("unexpected transport: %s %s", request.Method, request.URL.Path)
	}
	if err := json.NewDecoder(request.Body).Decode(&payload); err != nil || payload.Source != fixtureBindingSource ||
		request.Header.Get("Authorization") != "Bearer fixture-grant" || request.Header.Get("X-Fixture-Proof") == "" {
		t.Errorf("expected the trusted source and fixture proof, got %+v, %v", payload, err)
	}
	return payload
}

func fixtureBindingClient(t *testing.T, server *httptest.Server) *BindingClient {
	t.Helper()
	var proof atomic.Int32
	return NewBindingClient(server.Client(), func(ctx context.Context, command BindingRequest) (*http.Request, error) {
		payload, err := command.Payload()
		if err != nil {
			return nil, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/connector/v1/operation", bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer fixture-grant")
		request.Header.Set("X-Fixture-Proof", fmt.Sprint(proof.Add(1)))
		return request, nil
	})
}
