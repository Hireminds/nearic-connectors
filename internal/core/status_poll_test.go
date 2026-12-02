package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitStatusReadsAcceptedOperation(t *testing.T) {
	var submissions, reads atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Operation string        `json:"operation"`
			RequestID string        `json:"requestId"`
			DeviceID  string        `json:"deviceId"`
			Source    BindingSource `json:"context"`
		}
		if r.URL.Path != "/connector/v1/operation" || json.NewDecoder(r.Body).Decode(&body) != nil ||
			body.RequestID != "req-1" || body.DeviceID != "box-demo" || body.Source != fixtureBindingSource {
			t.Error("unexpected status request or changed conversation")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch body.Operation {
		case "get_status":
			submissions.Add(1)
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprint(w, `{"requestId":"req-1","outcome":"pending","retryAfterMs":2}`)
		case "read_status_result":
			read := reads.Add(1)
			if r.Header.Get("Authorization") != "Bearer fixture-grant" ||
				r.Header.Get("X-Fixture-Proof") != fmt.Sprint(read) {
				t.Error("read did not carry the original ID and fresh prepared authorization")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if read == 1 {
				w.WriteHeader(http.StatusAccepted)
				_, _ = fmt.Fprint(w, `{"requestId":"req-1","outcome":"pending","retryAfterMs":10}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"requestId":"req-1","outcome":"ok","firmwareVersion":"1.0.0","uptimeMs":42}`)
		default:
			t.Error("unexpected status operation")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	transport := NewStatusTransport(server.Client())
	endpoint := server.URL + "/connector/v1/operation"
	accepted, err := transport.DoStatus(testStatusOperation(t, ctx, endpoint, "req-1", "get_status"), "req-1")
	if err != nil || accepted.Outcome != StatusPending {
		t.Fatalf("DoStatus = %+v, %v; want pending", accepted, err)
	}
	prepared := 0
	lastPreparedAt := time.Now()
	result, err := transport.WaitStatus(ctx, accepted, func(readCtx context.Context, id string) (*http.Request, error) {
		wantDelay := 2 * time.Millisecond
		if prepared > 0 {
			wantDelay = 10 * time.Millisecond
		}
		if delay := time.Since(lastPreparedAt); delay < wantDelay {
			t.Errorf("read started after %v; want at least %v", delay, wantDelay)
		}
		lastPreparedAt = time.Now()
		prepared++
		request := testStatusOperation(t, readCtx, endpoint, id, "read_status_result")
		request.Header.Set("X-Fixture-Proof", fmt.Sprint(prepared))
		return request, nil
	})
	want := StatusResult{RequestID: "req-1", Outcome: StatusOK, FirmwareVersion: "1.0.0", UptimeMS: 42}
	if err != nil || result != want {
		t.Fatalf("WaitStatus = %+v, %v; want %+v", result, err, want)
	}
	if submissions.Load() != 1 || reads.Load() != 2 {
		t.Fatalf("submissions = %d, reads = %d; want one submission and two reads", submissions.Load(), reads.Load())
	}
}

func TestWaitStatusStopsAfterTerminalResponse(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		want       StatusResult
		wantErr    error
	}{
		{
			name: "revoked", statusCode: http.StatusForbidden,
			body: `{"outcome":"access_revoked"}`,
			want: StatusResult{RequestID: "req-1", Outcome: StatusAccessRevoked},
		},
		{
			name: "server deadline", statusCode: http.StatusOK,
			body: `{"requestId":"req-1","outcome":"no_fresh_response"}`,
			want: StatusResult{RequestID: "req-1", Outcome: StatusNoFreshResponse},
		},
		{
			name: "result removed after retention", statusCode: http.StatusNotFound,
			body: `{"outcome":"request_not_found"}`,
			want: StatusResult{RequestID: "req-1", Outcome: StatusRequestNotFound},
		},
		{
			name: "not found with success status", statusCode: http.StatusOK,
			body:    `{"requestId":"req-1","outcome":"request_not_found"}`,
			wantErr: ErrInvalidStatusResponse,
		},
		{
			name: "different operation", statusCode: http.StatusOK,
			body:    `{"requestId":"req-2","outcome":"ok","firmwareVersion":"1.0.0","uptimeMs":42}`,
			wantErr: ErrInvalidStatusResponse,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(test.statusCode)
				_, _ = fmt.Fprint(w, test.body)
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			transport := NewStatusTransport(server.Client())
			accepted := StatusResult{RequestID: "req-1", Outcome: StatusPending, RetryAfterMS: 1}
			prepared := 0
			result, err := transport.WaitStatus(ctx, accepted, func(ctx context.Context, id string) (*http.Request, error) {
				prepared++
				if prepared != 1 || id != accepted.RequestID {
					t.Fatalf("prepared read %d for operation %q", prepared, id)
				}
				return testStatusOperation(t, ctx, server.URL, id, "read_status_result"), nil
			})
			if !errors.Is(err, test.wantErr) || result != test.want || prepared != 1 {
				t.Fatalf("WaitStatus = %+v, %v (%d reads); want %+v, %v (one read)",
					result, err, prepared, test.want, test.wantErr)
			}
		})
	}
}

func TestWaitStatusStopsOnDeadlineBeforeNextRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	pending := StatusResult{RequestID: "req-1", Outcome: StatusPending, RetryAfterMS: 10_000}
	result, err := NewStatusTransport(nil).WaitStatus(ctx, pending, func(context.Context, string) (*http.Request, error) {
		t.Fatal("prepared a read after the deadline")
		return nil, nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || result != (StatusResult{}) {
		t.Fatalf("WaitStatus = %+v, %v; want local deadline error", result, err)
	}
}

func TestWaitStatusCancelsHTTPSRead(t *testing.T) {
	started := make(chan struct{})
	stopped := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-stopped:
		}
	}))
	defer server.Close()
	defer close(stopped)

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cause := errors.New("fixture cancelled")
	go func() {
		select {
		case <-started:
			cancel(cause)
		case <-stopped:
		}
	}()
	transport := NewStatusTransport(server.Client())
	pending := StatusResult{RequestID: "req-1", Outcome: StatusPending, RetryAfterMS: 1}
	result, err := transport.WaitStatus(ctx, pending, func(_ context.Context, id string) (*http.Request, error) {
		return testStatusOperation(t, context.Background(), server.URL, id, "read_status_result"), nil
	})
	if !errors.Is(err, cause) || result != (StatusResult{}) {
		t.Fatalf("WaitStatus = %+v, %v; want cancellation cause", result, err)
	}
}

func TestWaitStatusRejectsUnrepresentableInterval(t *testing.T) {
	pending := StatusResult{RequestID: "req-1", Outcome: StatusPending, RetryAfterMS: ^uint64(0)}
	result, err := NewStatusTransport(nil).WaitStatus(context.Background(), pending,
		func(context.Context, string) (*http.Request, error) {
			t.Fatal("prepared a read with an invalid delay")
			return nil, nil
		})
	if !errors.Is(err, ErrInvalidStatusResponse) || result != (StatusResult{}) {
		t.Fatalf("WaitStatus = %+v, %v; want an invalid-response error", result, err)
	}
}

func TestWaitStatusRejectsDispatchRequestBeforeSending(t *testing.T) {
	var received atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		received.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	pending := StatusResult{RequestID: "req-1", Outcome: StatusPending, RetryAfterMS: 1}
	_, err := NewStatusTransport(server.Client()).WaitStatus(context.Background(), pending,
		func(ctx context.Context, id string) (*http.Request, error) {
			return testStatusOperation(t, ctx, server.URL, id, "get_status"), nil
		})
	if !errors.Is(err, ErrInvalidStatusRequest) || received.Load() != 0 {
		t.Fatalf("poll error = %v, received requests = %d; want local rejection", err, received.Load())
	}
}

func testStatusOperation(t *testing.T, ctx context.Context, endpoint, requestID, operation string) *http.Request {
	t.Helper()
	body := fmt.Sprintf(`{"operation":%q,"requestId":%q,"deviceId":"box-demo","context":{"client":"codex","installationId":"install-demo","threadId":"thread-a"}}`, operation, requestID)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer fixture-grant")
	return request
}
