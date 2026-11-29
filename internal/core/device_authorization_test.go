package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

const fixtureDevicePrompt = `{
	"device_code":"private-device-code",
	"user_code":"ABCD-EFGH",
	"verification_uri":"https://login.fixture.test/device",
	"verification_uri_complete":"https://login.fixture.test/device?code=ABCD-EFGH",
	"expires_in":120,
	"interval":2
}`

func TestDeviceAuthorizationSendsInstallationFingerprintOnlyAtStart(t *testing.T) {
	const fingerprint = "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXowMTIzNDU"
	handler := func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error("invalid form")
		}
		switch r.URL.Path {
		case "/fixture/device":
			if len(r.PostForm) != 3 || r.PostForm.Get("client_id") != "fixture-client" ||
				r.PostForm.Get("scope") != "fixture-scope" ||
				r.PostForm.Get("installation_key_fingerprint") != fingerprint {
				t.Errorf("unexpected authorization form fields")
			}
			_, _ = fmt.Fprint(w, fixtureDevicePrompt)
		case "/fixture/token":
			if len(r.PostForm) != 3 || r.PostForm.Get("client_id") != "fixture-client" ||
				r.PostForm.Get("grant_type") != deviceCodeGrantType ||
				r.PostForm.Get("device_code") != "private-device-code" {
				t.Errorf("unexpected token form fields")
			}
			_, _ = fmt.Fprint(w, `{"access_token":"fixture-token","token_type":"Bearer","expires_in":3600,"grantId":"fixture-grant"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
	server := httptest.NewTLSServer(http.HandlerFunc(handler))
	defer server.Close()
	config := DeviceAuthorizationConfig{
		AuthorizationEndpoint: server.URL + "/fixture/device", TokenEndpoint: server.URL + "/fixture/token",
		ClientID: "fixture-client", Scope: "fixture-scope", InstallationKeyFingerprint: fingerprint,
	}
	client, err := NewDeviceAuthorizationClient(config, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	authorization, err := client.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	issued, err := authorization.wait(context.Background(), func(context.Context, time.Duration) error { return nil })
	if err != nil || issued.GrantID != "fixture-grant" || issued.ExpiresIn != time.Hour {
		t.Fatalf("unexpected token exchange outcome: %v", err)
	}
	config.InstallationKeyFingerprint = "not-a-sha256-fingerprint"
	if _, err := NewDeviceAuthorizationClient(config, server.Client()); !errors.Is(err, ErrInvalidDeviceAuthorizationConfig) {
		t.Fatalf("invalid fingerprint returned %v", err)
	}
}

func TestDeviceAuthorizationPendingSlowDownAndSuccess(t *testing.T) {
	var calls atomic.Int32
	responses := []string{
		`{"error":"authorization_pending"}`,
		`{"error":"slow_down"}`,
		`{"error":"authorization_pending"}`,
		`{"access_token":"fixture-token","token_type":"Bearer","expires_in":1800,"scope":"nearic.read","grantId":"grant-1"}`,
	}
	client := deviceAuthorizationFixture(t, fixtureDevicePrompt, func(w http.ResponseWriter, _ *http.Request) {
		index := int(calls.Add(1)) - 1
		if index >= len(responses) {
			t.Error("received a poll after success")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if index < len(responses)-1 {
			w.WriteHeader(http.StatusBadRequest)
		}
		_, _ = fmt.Fprint(w, responses[index])
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := time.Now()
	authorization, err := client.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prompt := authorization.Prompt()
	if prompt.UserCode != "ABCD-EFGH" || prompt.VerificationURI != "https://login.fixture.test/device" ||
		prompt.VerificationURIComplete != "https://login.fixture.test/device?code=ABCD-EFGH" ||
		prompt.ExpiresAt.Before(started.Add(120*time.Second)) {
		t.Fatalf("unexpected prompt: %+v", prompt)
	}

	var delays []time.Duration
	token, err := authorization.wait(ctx, func(_ context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantToken := DeviceAccessToken{
		AccessToken: "fixture-token", TokenType: "Bearer", ExpiresIn: 30 * time.Minute,
		Scope: "nearic.read", GrantID: "grant-1",
	}
	if token != wantToken {
		t.Fatalf("token = %+v; want %+v", token, wantToken)
	}
	wantDelays := []time.Duration{2 * time.Second, 2 * time.Second, 7 * time.Second, 7 * time.Second}
	if !reflect.DeepEqual(delays, wantDelays) || calls.Load() != int32(len(wantDelays)) {
		t.Fatalf("delays = %v, polls = %d; want %v", delays, calls.Load(), wantDelays)
	}
	if _, err := authorization.Wait(ctx); !errors.Is(err, ErrDeviceAuthorizationAlreadyPolled) {
		t.Fatalf("second Wait returned %v", err)
	}
}

func TestDeviceAuthorizationDefaultInterval(t *testing.T) {
	client := deviceAuthorizationFixture(t, `{
	  "device_code":"private-device-code","user_code":"ABCD-EFGH",
	  "verification_uri":"https://login.fixture.test/device","expires_in":60
	}`, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"fixture-token","token_type":"Bearer"}`)
	})
	authorization, err := client.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	token, err := authorization.wait(context.Background(), func(_ context.Context, delay time.Duration) error {
		if delay != 5*time.Second {
			t.Errorf("interval = %v; want 5s", delay)
		}
		return nil
	})
	if err != nil || token.Scope != "nearic.read nearic.write" || token.ExpiresIn != 0 {
		t.Fatalf("token = %+v, %v", token, err)
	}
}

func TestDeviceAuthorizationStopsOnTerminalResponse(t *testing.T) {
	tests := []struct {
		name string
		body string
		want error
	}{
		{"access denied", `{"error":"access_denied"}`, ErrDeviceAuthorizationDenied},
		{"expired", `{"error":"expired_token"}`, ErrDeviceAuthorizationExpired},
		{"other OAuth error", `{"error":"invalid_client"}`, ErrInvalidDeviceAuthorizationResponse},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			client := deviceAuthorizationFixture(t, fixtureDevicePrompt, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, test.body)
			})
			authorization, err := client.Start(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			_, err = authorization.wait(context.Background(), func(context.Context, time.Duration) error { return nil })
			if !errors.Is(err, test.want) || calls.Load() != 1 {
				t.Fatalf("poll error = %v, count = %d; want %v and one poll", err, calls.Load(), test.want)
			}
		})
	}
}

func TestDeviceAuthorizationLocalExpiryPreventsPolling(t *testing.T) {
	client := deviceAuthorizationFixture(t, fixtureDevicePrompt, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("polled after expiry")
		w.WriteHeader(http.StatusBadRequest)
	})
	authorization, err := client.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	authorization.prompt.ExpiresAt = time.Now().Add(-time.Second)
	if _, err := authorization.Wait(context.Background()); !errors.Is(err, ErrDeviceAuthorizationExpired) {
		t.Fatalf("Wait error = %v; want local expiry", err)
	}
}

func TestDeviceAuthorizationCancelsInFlightPoll(t *testing.T) {
	started := make(chan struct{})
	stop := make(chan struct{})
	client := deviceAuthorizationFixture(t, fixtureDevicePrompt, func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	})
	defer close(stop)
	authorization, err := client.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	authorization.interval = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan error, 1)
	go func() {
		_, err := authorization.Wait(ctx)
		ready <- err
	}()
	select {
	case <-started:
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("expected a poll")
	}
	select {
	case err := <-ready:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Wait error = %v; want cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not stop")
	}
}

func TestDeviceAuthorizationBacksOffAfterRequestTimeout(t *testing.T) {
	var calls atomic.Int32
	stop := make(chan struct{})
	client := deviceAuthorizationFixture(t, fixtureDevicePrompt, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			select {
			case <-stop:
			case <-r.Context().Done():
			}
			return
		}
		_, _ = fmt.Fprint(w, `{"access_token":"fixture-token","token_type":"Bearer"}`)
	})
	defer close(stop)
	authorization, err := client.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	client.client.Timeout = 250 * time.Millisecond

	var delays []time.Duration
	token, err := authorization.wait(context.Background(), func(_ context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		return nil
	})
	wantDelays := []time.Duration{2 * time.Second, 4 * time.Second}
	if err != nil || token.AccessToken != "fixture-token" || !reflect.DeepEqual(delays, wantDelays) {
		t.Fatalf("delays = %v, token = %+v, error = %v; want %v and success", delays, token, err, wantDelays)
	}
}

func TestDeviceAuthorizationRequiresHTTPS(t *testing.T) {
	_, err := NewDeviceAuthorizationClient(DeviceAuthorizationConfig{
		AuthorizationEndpoint: "http://login.fixture.test/device",
		TokenEndpoint:         "https://login.fixture.test/token",
		ClientID:              "fixture-client",
	}, nil)
	if !errors.Is(err, ErrInvalidDeviceAuthorizationConfig) {
		t.Fatalf("got %v; want invalid-endpoint error", err)
	}
}

func deviceAuthorizationFixture(t *testing.T, authResponse string, poll http.HandlerFunc) *DeviceAuthorizationClient {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Error("expected a form POST")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("invalid form: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.PostForm.Get("client_id") != "fixture-client" {
			t.Error("client ID did not reach the endpoint")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/issue-code":
			if r.PostForm.Get("scope") != "nearic.read nearic.write" || len(r.PostForm) != 2 {
				t.Error("unexpected device authorization form")
			}
			_, _ = fmt.Fprint(w, authResponse)
		case "/exchange-code":
			if r.PostForm.Get("grant_type") != deviceCodeGrantType ||
				r.PostForm.Get("device_code") != "private-device-code" || len(r.PostForm) != 3 {
				t.Error("unexpected device token form")
			}
			poll(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewDeviceAuthorizationClient(DeviceAuthorizationConfig{
		AuthorizationEndpoint: server.URL + "/issue-code",
		TokenEndpoint:         server.URL + "/exchange-code",
		ClientID:              "fixture-client",
		Scope:                 "nearic.read nearic.write",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return client
}
