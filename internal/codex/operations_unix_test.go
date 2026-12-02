//go:build linux || darwin

package codex

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

func TestVerifiedHostOperationsOverStdioAndHTTPS(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const (
		threadA    = "00000000-0000-4000-8000-000000000001"
		threadB    = "00000000-0000-4000-8000-000000000002"
		device     = "00000000-0000-4000-8000-000000000003"
		intentID   = "00000000-0000-4000-8000-000000000004"
		generation = "00000000-0000-4000-8000-000000000005"
	)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	key, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	put := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(keyName, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))
	var lock sync.Mutex
	var approved, bound, revoked, registered bool
	var verificationURIComplete string
	nonces := map[string]bool{}
	seen := map[string]int{}
	acceptedStatus := map[string]string{}
	channels := map[string]string{}
	var service *httptest.Server
	now := time.Now().UTC().Truncate(time.Second)
	service = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		w.Header().Set("Content-Type", "application/json")
		seen[req.URL.Path]++
		switch req.URL.Path {
		case "/device":
			if req.ParseForm() != nil || req.FormValue("installation_key_fingerprint") == "" || req.FormValue("client_id") != "fixture-client" {
				t.Error("OAuth device flow did not identify the installation")
			}
			fmt.Fprintf(w, `{"device_code":"synthetic-device","user_code":"ABCD-EFGH","verification_uri":%q,"verification_uri_complete":%q,"interval":1,"expires_in":15}`,
				service.URL+"/verify", verificationURIComplete)
			return
		case "/token":
			if req.ParseForm() != nil || req.FormValue("device_code") != "synthetic-device" || req.Form.Has("installation_key_fingerprint") {
				t.Error("invalid OAuth token polling fields")
			}
			io.WriteString(w, `{"access_token":"synthetic-bearer","token_type":"Bearer","expires_in":600,"scope":"nearic:connector","grantId":"fixture-grant"}`)
			return
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
		}
		params := strings.TrimPrefix(req.Header.Get("Signature-Input"), "sig1=")
		signature, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(strings.TrimPrefix(req.Header.Get("Signature"), "sig1=:"), ":"))
		sum := sha256.Sum256(body)
		contentDigest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
		signedBase := fmt.Sprintf("\"@method\": POST\n\"@target-uri\": %s\n\"content-digest\": %s\n\"content-type\": application/json\n\"authorization\": Bearer synthetic-bearer\n\"@signature-params\": %s", service.URL+req.URL.Path, contentDigest, params)
		if err != nil || !ed25519.Verify(pub, []byte(signedBase), signature) || req.Header.Get("Content-Digest") != contentDigest ||
			req.Header.Get("Authorization") != "Bearer synthetic-bearer" || nonces[params] || !strings.HasSuffix(params, `;keyid="fixture-key";tag="nearic-context-v1"`) {
			t.Error("unsigned, changed or repeated operation")
		}
		nonces[params] = true
		if req.URL.Path == "/register" {
			registered = true
			io.WriteString(w, `{"outcome":"ok","grantId":"fixture-grant","installationId":"fixture-install","keyId":"fixture-key"}`)
			return
		}
		if req.URL.Path == "/connector/v1/channels/use" {
			var fields map[string]string
			if json.Unmarshal(body, &fields) != nil || len(fields) != 1 || !threadID.MatchString(fields["channelKey"]) ||
				fields["channelKey"] == threadA || !registered {
				t.Error("channel did not use a private opaque key and the existing registered grant")
			}
			key := fields["channelKey"]
			if channels[key] == "" {
				channels[key] = core.NewOperationID()
			}
			fmt.Fprintf(w, `{"outcome":"connected","channelId":%q,"device":{"deviceId":%q,"name":"Studio"}}`, channels[key], device)
			return
		}
		var operation struct {
			Operation, DeviceID, RequestID, ChannelID string
			Context                                   struct{ ThreadID string }
		}
		if json.Unmarshal(body, &operation) != nil || operation.RequestID == "" || !registered {
			t.Error("invalid operation or installation")
		}
		seen[operation.Operation]++
		route := operation.Context.ThreadID
		if operation.ChannelID == "" {
			if route != threadA && route != threadB {
				t.Error("expected verified legacy conversation")
			}
		} else {
			if route != "" || bytes.Contains(body, []byte(`"context"`)) || operation.DeviceID != device {
				t.Error("channel status contained native context or the wrong BOX")
			}
			known := false
			for _, id := range channels {
				known = known || id == operation.ChannelID
			}
			if !known {
				t.Error("operation used a channel that was never issued")
			}
			route = operation.ChannelID
		}
		if revoked {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"outcome":"access_revoked"}`)
			return
		}
		switch operation.Operation {
		case "prepare_bind":
			fmt.Fprintf(w, `{"outcome":"ok","requestId":%q,"intentId":%q,"deviceId":%q,"expiresAt":%q}`, operation.RequestID, intentID, device, now.Add(5*time.Minute).Format(time.RFC3339))
		case "bind":
			if !approved {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprintf(w, `{"outcome":"access_denied","requestId":%q}`, operation.RequestID)
				return
			}
			bound = true
			fmt.Fprintf(w, `{"outcome":"ok","requestId":%q,"deviceId":%q,"bindingId":%q,"confirmedAt":%q,"retryUntil":%q}`,
				operation.RequestID, device, generation, now.Format(time.RFC3339), now.Add(24*time.Hour).Format(time.RFC3339))
		case "cancel_bind":
			fmt.Fprintf(w, `{"outcome":"confirmation_cancelled","requestId":%q}`, operation.RequestID)
		case "get_status":
			if operation.ChannelID == "" && (!bound || operation.Context.ThreadID != threadA) {
				io.WriteString(w, `{"outcome":"binding_required"}`)
				return
			}
			acceptedStatus[operation.RequestID] = route
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprintf(w, `{"outcome":"pending","requestId":%q,"retryAfterMs":1,"channelId":%q}`, operation.RequestID, operation.ChannelID)
		case "read_status_result":
			if acceptedStatus[operation.RequestID] != route {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, `{"outcome":"request_not_found"}`)
				return
			}
			fmt.Fprintf(w, `{"outcome":"ok","requestId":%q,"firmwareVersion":"fixture-1","uptimeMs":0,"channelId":%q}`, operation.RequestID, operation.ChannelID)
		default:
			t.Error("unexpected tool operation")
		}
	}))
	defer service.Close()
	put("ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: service.Certificate().Raw}))
	cfg := &installation{installationConfig: installationConfig{
		Origin: service.URL, DeviceCodePath: "/device", TokenPath: "/token", RegistrationPath: "/register", OperationPath: "/operations",
		OwnerIntentPath: "/verify/{intentId}", ClientID: "fixture-client", Scope: "nearic:connector", InstallationID: "fixture-install", KeyID: "fixture-key",
	}, dir: dir}
	const userCode = "ABCD-EFGH"
	verificationURI := service.URL + "/verify"
	verificationWithCode := verificationURI + "?user_code=" + userCode
	for _, tc := range []struct{ complete, expected string }{
		{"", "Откройте на другом компьютере " + verificationURI + " и введите код " + userCode},
		{verificationWithCode, "Откройте на другом компьютере " + verificationWithCode + " (код подтверждения " + userCode + ")"},
	} {
		lock.Lock()
		verificationURIComplete = tc.complete
		lock.Unlock()
		var terminal bytes.Buffer
		if err := cfg.login(context.Background(), &terminal); err != nil {
			t.Fatal(err)
		}
		prompt, _, _ := strings.Cut(terminal.String(), "\n")
		if prompt != tc.expected {
			t.Fatalf("unexpected login prompt %q", prompt)
		}
	}

	call := func(name, arguments, thread string) toolsResult {
		t.Helper()
		raw := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s,"_meta":{"threadId":%q}}}`+"\n", name, arguments, thread)
		input := strings.NewReader(raw)
		var output bytes.Buffer
		verify := func(in io.Reader, out io.Writer) error {
			if in != input || out != &output {
				return errUnverified
			}
			return nil
		}
		err := serveOperations(context.Background(), input, &output, "fixture", verify, func(ctx context.Context, call verifiedOperation) toolsResult {
			return cfg.executeOperation(ctx, call, "Fixture login required.")
		})
		if err != nil {
			t.Fatal(err)
		}
		result, _ := decodeToolResult(t, json.NewDecoder(&output))
		return result
	}
	deviceArg := fmt.Sprintf(`{"deviceId":%q}`, device)
	assertOutcome := func(result toolsResult, want string) {
		t.Helper()
		if result.Outcome != want {
			t.Fatalf("outcome=%q, want %q", result.Outcome, want)
		}
	}
	// A legacy client can request status before it opens a channel.
	assertOutcome(call(status, deviceArg, threadB), "binding_required")
	// Channel registration proceeds even while a legacy writer holds its own lock.
	unlock, err := cfg.lock()
	if err != nil {
		t.Fatal(err)
	}
	var channelsOpened [2]toolsResult
	var opening sync.WaitGroup
	for i, id := range []string{threadA, threadB} {
		opening.Add(1)
		go func() {
			defer opening.Done()
			channelsOpened[i] = call(use, "{}", id)
		}()
	}
	opening.Wait()
	unlock()
	for _, result := range channelsOpened {
		if result.Outcome != "connected" || result.ChannelID == "" || result.Device == nil || result.Device.ID != device {
			t.Fatalf("channel before any binding: %+v", result)
		}
	}
	if channelsOpened[0].ChannelID == channelsOpened[1].ChannelID || call(use, "{}", threadA).ChannelID != channelsOpened[0].ChannelID {
		t.Fatal("simultaneous A and B must have distinct channels and a repeated A must retain its channel")
	}
	// The BOX has no active voice binding. The optional device is inferred
	// from the calling chat, and the read is forbidden in its neighbor.
	first := call(status, "{}", threadB)
	assertOutcome(first, "ok")
	if first.ChannelID != channelsOpened[1].ChannelID {
		t.Fatal("response addressed to the wrong channel")
	}
	assertOutcome(call(status, fmt.Sprintf(`{"requestId":%q}`, first.RequestID), threadA), "request_not_found")
	assertOutcome(call(prepare, deviceArg, ""), "context_unverified")
	assertOutcome(call(status, fmt.Sprintf(`{"deviceId":%q,"threadId":%q}`, device, threadB), threadA), "invalid_arguments")
	assertOutcome(call(prepare, deviceArg, threadB), "confirmation_pending")
	assertOutcome(call(cancel, `{}`, threadB), "confirmation_cancelled")
	assertOutcome(call(prepare, deviceArg, threadA), "confirmation_pending")
	assertOutcome(call(confirm, `{}`, threadB), "request_not_found")
	assertOutcome(call(confirm, `{}`, threadA), "access_denied")
	lock.Lock()
	approved = true
	lock.Unlock()
	assertOutcome(call(confirm, `{}`, threadA), "ok")
	assertOutcome(call(status, deviceArg, threadB), "ok")
	live := call(status, deviceArg, threadA)
	assertOutcome(live, "ok")
	if live.FirmwareVersion != "fixture-1" || live.UptimeMS == nil || *live.UptimeMS != 0 {
		t.Fatalf("wrong live response: %+v", live)
	}
	readArg := fmt.Sprintf(`{"deviceId":%q,"requestId":%q}`, device, live.RequestID)
	assertOutcome(call(status, readArg, threadA), "ok")
	assertOutcome(call(status, readArg, threadB), "request_not_found")
	lock.Lock()
	revoked = true
	lock.Unlock()
	assertOutcome(call(status, deviceArg, threadA), "access_revoked")
	assertOutcome(call(status, readArg, threadA), "access_revoked")
	lock.Lock()
	defer lock.Unlock()
	if seen["get_status"] != 5 || seen["read_status_result"] != 7 || seen["bind"] != 2 || seen["cancel_bind"] != 1 {
		t.Fatalf("unexpected dispatch counts: %+v", seen)
	}
}

func TestPingChoosesBetweenThisChatsBoxes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := context.Background()
	inst := &installation{installationConfig: installationConfig{Origin: "https://fixture.invalid", InstallationID: "local"}}
	session := &boundClient{installation: inst, access: grant{ID: "owner", Fingerprint: "key"}}
	call := verifiedOperation{name: status, namespace: "client", thread: "A", args: map[string]string{}}
	missing := session.channelOperation(ctx, call)
	if missing.Outcome != "channel_required" {
		t.Fatalf("ping before use: %+v", missing)
	}
	db, err := core.OpenRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := core.RouteAddress{Origin: inst.Origin, Installation: inst.InstallationID, Fingerprint: "key", Namespace: "client", Native: "A"}
	key, err := a.Key(ctx, db, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Workshop", "Office"} {
		box := core.ChannelDevice{ID: core.NewOperationID(), Name: name}
		response := core.ChannelResult{Outcome: "connected", ChannelID: core.NewOperationID(), Device: &box}
		if err := core.RememberChannel(ctx, db, key, "owner", response); err != nil {
			t.Fatal(err)
		}
	}
	result := session.channelOperation(ctx, call)
	if result.Outcome != "selection_required" || len(result.Devices) != 2 || result.Devices[0].Name != "Office" {
		t.Fatalf("selection: %+v", result)
	}
	call.thread = "B"
	if result = session.channelOperation(ctx, call); result.Outcome != "channel_required" || len(result.Devices) != 0 {
		t.Fatalf("another chat saw A's devices: %+v", result)
	}
}
