package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStatusTransportHTTPSResults(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		payload    string
		want       StatusResult
	}{
		{
			name: "fresh status", statusCode: http.StatusOK,
			payload: `{"requestId":"req-1","outcome":"ok","firmwareVersion":"0.0.1","uptimeMs":0}`,
			want:    StatusResult{RequestID: "req-1", Outcome: StatusOK, FirmwareVersion: "0.0.1"},
		},
		{
			name: "pending", statusCode: http.StatusAccepted,
			payload: `{"requestId":"req-1","outcome":"pending","retryAfterMs":1000}`,
			want:    StatusResult{RequestID: "req-1", Outcome: StatusPending, RetryAfterMS: 1000},
		},
		{
			name: "service timed out", statusCode: http.StatusOK,
			payload: `{"requestId":"req-1","outcome":"no_fresh_response"}`,
			want:    StatusResult{RequestID: "req-1", Outcome: StatusNoFreshResponse},
		},
		{
			name: "device unavailable", statusCode: http.StatusServiceUnavailable,
			payload: `{"requestId":"req-1","outcome":"device_unavailable"}`,
			want:    StatusResult{RequestID: "req-1", Outcome: StatusDeviceUnavailable},
		},
		{
			name: "access revoked", statusCode: http.StatusForbidden,
			payload: `{"outcome":"access_revoked"}`,
			want:    StatusResult{Outcome: StatusAccessRevoked},
		},
		{
			name: "context refused before request lookup", statusCode: http.StatusForbidden,
			payload: `{"outcome":"context_unverified"}`,
			want:    StatusResult{Outcome: StatusContextUnverified},
		},
		{
			name: "conflicting request", statusCode: http.StatusConflict,
			payload: `{"outcome":"request_conflict"}`,
			want:    StatusResult{Outcome: StatusRequestConflict},
		},
		{
			name: "binding changed", statusCode: http.StatusConflict,
			payload: `{"requestId":"req-1","outcome":"binding_required"}`,
			want:    StatusResult{RequestID: "req-1", Outcome: StatusBindingRequired},
		},
		{
			name: "unbound conversation rejected before creation", statusCode: http.StatusOK,
			payload: `{"outcome":"binding_required"}`,
			want:    StatusResult{Outcome: StatusBindingRequired},
		},
		{
			name: "busy device rejected before creation", statusCode: http.StatusOK,
			payload: `{"outcome":"device_busy"}`,
			want:    StatusResult{Outcome: StatusDeviceBusy},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer fixture-grant" {
					t.Error("prepared request did not reach the server")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(test.statusCode)
				_, _ = fmt.Fprint(w, test.payload)
			}))
			defer server.Close()

			request := testStatusRequest(t, context.Background(), server.URL)
			result, err := NewStatusTransport(server.Client()).DoStatus(request, "req-1")
			if err != nil || result != test.want {
				t.Fatalf("DoStatus = %+v, %v; want %+v", result, err, test.want)
			}
		})
	}
}

func TestStatusTransportRejectsUncorrelatedOrMalformedResults(t *testing.T) {
	tests := map[string]string{
		"wrong request ID":            `{"requestId":"req-old","outcome":"ok","firmwareVersion":"0.0.1","uptimeMs":100}`,
		"wrong ID on binding refusal": `{"requestId":"req-old","outcome":"binding_required"}`,
		"missing ID on success":       `{"outcome":"ok","firmwareVersion":"0.0.1","uptimeMs":100}`,
		"missing request ID":          `{"outcome":"access_revoked"}`,
		"unknown outcome":             `{"requestId":"req-1","outcome":"unexpected"}`,
		"missing firmware version":    `{"requestId":"req-1","outcome":"ok","uptimeMs":100}`,
		"missing uptime":              `{"requestId":"req-1","outcome":"ok","firmwareVersion":"0.0.1"}`,
		"negative uptime":             `{"requestId":"req-1","outcome":"ok","firmwareVersion":"0.0.1","uptimeMs":-1}`,
		"fractional uptime":           `{"requestId":"req-1","outcome":"ok","firmwareVersion":"0.0.1","uptimeMs":1.2}`,
		"missing retry interval":      `{"requestId":"req-1","outcome":"pending"}`,
		"trailing request":            `{"requestId":"req-1","outcome":"access_revoked"}{}`,
	}
	for name, payload := range tests {
		t.Run(name, func(t *testing.T) {
			result, err := decodeStatusResponse([]byte(payload), "req-1", "", http.StatusOK)
			if !errors.Is(err, ErrInvalidStatusResponse) || result != (StatusResult{}) {
				t.Fatalf("decodeStatusResponse = %+v, %v; want an invalid-response error", result, err)
			}
		})
	}
}

func TestStatusTransportRejectsOversizedResponse(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, strings.Repeat(" ", maxConnectorResponseSize+1))
	}))
	defer server.Close()

	request := testStatusRequest(t, context.Background(), server.URL)
	_, err := NewStatusTransport(server.Client()).DoStatus(request, "req-1")
	if !errors.Is(err, ErrInvalidStatusResponse) {
		t.Fatalf("DoStatus error = %v; want an invalid-response error", err)
	}
}

func TestStatusTransportDoesNotFollowRedirects(t *testing.T) {
	var redirected atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			redirected.Store(true)
			_, _ = fmt.Fprint(w, `{"requestId":"req-1","outcome":"ok","firmwareVersion":"0.0.1","uptimeMs":100}`)
			return
		}
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer server.Close()

	request := testStatusRequest(t, context.Background(), server.URL)
	_, err := NewStatusTransport(server.Client()).DoStatus(request, "req-1")
	if !errors.Is(err, ErrInvalidStatusResponse) || redirected.Load() {
		t.Fatalf("DoStatus error = %v, followed redirect = %v", err, redirected.Load())
	}
}

func TestStatusTransportRejectsPlainHTTP(t *testing.T) {
	request := testStatusRequest(t, context.Background(), "http://127.0.0.1")
	_, err := NewStatusTransport(nil).DoStatus(request, "req-1")
	if !errors.Is(err, ErrInvalidStatusRequest) {
		t.Fatalf("DoStatus error = %v; want an invalid-request error", err)
	}
}

func TestStatusTransportRejectsSuccessOnHTTPError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"requestId":"req-1","outcome":"ok","firmwareVersion":"0.0.1","uptimeMs":100}`)
	}))
	defer server.Close()

	request := testStatusRequest(t, context.Background(), server.URL)
	_, err := NewStatusTransport(server.Client()).DoStatus(request, "req-1")
	if !errors.Is(err, ErrInvalidStatusResponse) {
		t.Fatalf("DoStatus error = %v; want an invalid-response error", err)
	}
}

func TestStatusTransportStopsWhenContextEnds(t *testing.T) {
	tests := []struct {
		name       string
		newContext func() (context.Context, context.CancelFunc)
		want       error
	}{
		{"cancelled", func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		}, context.Canceled},
		{"deadline", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 50*time.Millisecond)
		}, context.DeadlineExceeded},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			started := make(chan struct{})
			stop := make(chan struct{})
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				select {
				case <-r.Context().Done():
				case <-stop:
				}
			}))
			defer server.Close()
			defer close(stop)

			ctx, cancel := test.newContext()
			defer cancel()
			request := testStatusRequest(t, ctx, server.URL)
			transport := NewStatusTransport(server.Client())
			result := make(chan error, 1)
			go func() {
				_, err := transport.DoStatus(request, "req-1")
				result <- err
			}()
			if test.want == context.Canceled {
				select {
				case <-started:
					cancel()
				case <-time.After(2 * time.Second):
					t.Fatal("request did not reach the test server")
				}
			}
			select {
			case err := <-result:
				if !errors.Is(err, test.want) {
					t.Fatalf("DoStatus error = %v; want %v", err, test.want)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("request did not stop")
			}
		})
	}
}

func testStatusRequest(t *testing.T, ctx context.Context, endpoint string) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint,
		strings.NewReader(`{"operation":"get_status","requestId":"req-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer fixture-grant")
	return request
}

func TestChannelStatusCorrelatesEveryAcceptedResult(t *testing.T) {
	const channel = "00000000-0000-4000-8000-000000000001"
	const other = "00000000-0000-4000-8000-000000000002"
	for _, id := range []string{"", other, channel} {
		for _, payload := range []string{
			`{"outcome":"pending","requestId":"req","retryAfterMs":1,"channelId":%q}`,
			`{"outcome":"ok","requestId":"req","firmwareVersion":"1","uptimeMs":0,"channelId":%q}`,
			`{"outcome":"no_fresh_response","requestId":"req","channelId":%q}`,
		} {
			got, err := decodeStatusResponse([]byte(fmt.Sprintf(payload, id)), "req", channel, http.StatusOK)
			if id == channel {
				if err != nil || got.ChannelID != channel {
					t.Fatalf("lost channel: %+v, %v", got, err)
				}
			} else if !errors.Is(err, ErrInvalidStatusResponse) {
				t.Fatalf("accepted unrelated channel %q: %+v", id, got)
			}
		}
	}
}
