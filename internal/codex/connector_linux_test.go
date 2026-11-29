package codex

import (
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
)

func TestInstalledAdapterUsesOwnerApprovalAndHostContext(t *testing.T) {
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
	nonces := map[string]bool{}
	seen := map[string]int{}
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
			fmt.Fprintf(w, `{"device_code":"synthetic-device","user_code":"ABCD-EFGH","verification_uri":%q,"interval":1,"expires_in":15}`, service.URL+"/verify")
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
		var operation struct {
			Operation, DeviceID, RequestID string
			Context                        struct{ ThreadID string }
		}
		if json.Unmarshal(body, &operation) != nil || operation.RequestID == "" || !registered {
			t.Error("invalid operation or installation")
		}
		seen[operation.Operation]++
		if operation.Context.ThreadID != threadA && operation.Context.ThreadID != threadB {
			t.Error("expected actual host context")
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
		case "get_status":
			if !bound || operation.Context.ThreadID != threadA {
				io.WriteString(w, `{"outcome":"binding_required"}`)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprintf(w, `{"outcome":"pending","requestId":%q,"retryAfterMs":1}`, operation.RequestID)
		case "read_status_result":
			fmt.Fprintf(w, `{"outcome":"ok","requestId":%q,"firmwareVersion":"fixture-1","uptimeMs":0}`, operation.RequestID)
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
	if err := cfg.login(context.Background(), io.Discard); err != nil {
		t.Fatal(err)
	}

	call := func(name, arguments, thread string) toolsResult {
		t.Helper()
		var request rpcRequest
		raw := fmt.Sprintf(`{"params":{"name":%q,"arguments":%s,"_meta":{"threadId":%q}}}`, name, arguments, thread)
		if err := json.Unmarshal([]byte(raw), &request); err != nil {
			t.Fatal(err)
		}
		return cfg.callTool(context.Background(), request)
	}
	deviceArg := fmt.Sprintf(`{"deviceId":%q}`, device)
	assertOutcome := func(result toolsResult, want string) {
		t.Helper()
		if result.Outcome != want {
			t.Fatalf("outcome=%q, want %q", result.Outcome, want)
		}
	}
	assertOutcome(call(prepare, deviceArg, ""), "context_unverified")
	assertOutcome(call(status, fmt.Sprintf(`{"deviceId":%q,"threadId":%q}`, device, threadB), threadA), "invalid_arguments")
	assertOutcome(call(prepare, deviceArg, threadA), "confirmation_pending")
	assertOutcome(call(confirm, `{}`, threadB), "request_not_found")
	assertOutcome(call(confirm, `{}`, threadA), "access_denied")
	lock.Lock()
	approved = true
	lock.Unlock()
	assertOutcome(call(confirm, `{}`, threadA), "ok")
	assertOutcome(call(status, deviceArg, threadB), "binding_required")
	live := call(status, deviceArg, threadA)
	assertOutcome(live, "ok")
	if live.FirmwareVersion != "fixture-1" || live.UptimeMS == nil || *live.UptimeMS != 0 {
		t.Fatalf("wrong live response: %+v", live)
	}
	lock.Lock()
	revoked = true
	lock.Unlock()
	assertOutcome(call(status, deviceArg, threadA), "access_revoked")
	lock.Lock()
	defer lock.Unlock()
	if seen["get_status"] != 3 || seen["read_status_result"] != 1 || seen["bind"] != 2 {
		t.Fatalf("unexpected dispatch counts: %+v", seen)
	}
}
