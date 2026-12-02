//go:build linux || darwin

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
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

func TestPingGrantRenewsAcrossConversationsAndRecoversLostResponse(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	public, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	put := func(name string, raw []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(keyName, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}))
	const (
		threadA = "00000000-0000-4000-8000-000000000001"
		threadB = "00000000-0000-4000-8000-000000000002"
		device  = "00000000-0000-4000-8000-000000000003"
		grantID = "ping-owner-grant"
	)
	var service *httptest.Server
	var lock sync.Mutex
	nonceInputs := map[string]bool{}
	channels := map[string]string{}
	rotations := map[string]string{}
	var tokenRound, droppedRefresh, refreshRequests int
	var initialID string
	var revoked bool
	service = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		w.Header().Set("Content-Type", "application/json")
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if req.URL.Path == "/device" {
			form, _ := url.ParseQuery(string(body))
			if form.Get("scope") != pingScope || form.Get("client_id") != "fixture-client" ||
				form.Get("installation_key_fingerprint") == "" || req.Header.Get("Signature") != "" {
				t.Error("invalid ping-only device request")
			}
			fmt.Fprintf(w, `{"device_code":"one-use-secret","user_code":"ABCD-EFGH","verification_uri":%q,"interval":1,"expires_in":15}`, service.URL+"/verify")
			return
		}

		sum := sha256.Sum256(body)
		digest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
		contentType := req.Header.Get("Content-Type")
		authorization := req.Header.Get("Authorization")
		input := strings.TrimPrefix(req.Header.Get("Signature-Input"), "sig1=")
		encodedSig := strings.TrimSuffix(strings.TrimPrefix(req.Header.Get("Signature"), "sig1=:"), ":")
		signature, err := base64.StdEncoding.DecodeString(encodedSig)
		base := fmt.Sprintf("\"@method\": POST\n\"@target-uri\": %s\n\"content-digest\": %s\n\"content-type\": %s\n\"authorization\": %s\n\"@signature-params\": %s",
			service.URL+req.URL.Path, digest, contentType, authorization, input)
		if err != nil || !ed25519.Verify(public, []byte(base), signature) || req.Header.Get("Content-Digest") != digest ||
			nonceInputs[input] || !strings.HasSuffix(input, `;keyid="fixture-key";tag="nearic-context-v1"`) {
			t.Error("missing, repeated, or incorrect installation signature")
		}
		nonceInputs[input] = true
		switch req.URL.Path {
		case "/token":
			form, _ := url.ParseQuery(string(body))
			id := form.Get("request_id")
			if contentType != "application/x-www-form-urlencoded" || !threadID.MatchString(id) ||
				form.Get("client_id") != "fixture-client" || len(form) != 4 {
				t.Error("invalid signed token form")
			}
			switch form.Get("grant_type") {
			case "urn:ietf:params:oauth:grant-type:device_code":
				if authorization != "Bearer one-use-secret" || form.Get("device_code") != "one-use-secret" {
					t.Error("invalid initial exchange")
				}
				if initialID == "" {
					initialID = id
					tokenRound = 1
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				if initialID != id || tokenRound != 1 {
					t.Error("initial exchange retry lost its identity")
				}
			case "refresh_token":
				refreshRequests++
				secret := form.Get("refresh_token")
				if authorization != "Bearer "+secret {
					t.Error("signature proof used a different refresh secret")
				}
				if revoked {
					w.WriteHeader(http.StatusBadRequest)
					io.WriteString(w, `{"error":"invalid_grant"}`)
					return
				}
				if previousID, ok := rotations[secret]; ok {
					if previousID != id {
						t.Error("refresh retry used a new request ID")
					}
				} else if secret == fmt.Sprintf("refresh-%d", tokenRound) {
					rotations[secret] = id
					tokenRound++
				} else {
					t.Error("refresh used a stale token")
				}
				if droppedRefresh > 0 {
					droppedRefresh--
					w.WriteHeader(http.StatusBadGateway)
					return
				}
			default:
				t.Error("unexpected OAuth grant type")
			}
			fmt.Fprintf(w, `{"access_token":"access-%d","refresh_token":"refresh-%d","scope":%q,"token_type":"Bearer","expires_in":3600,"grantId":%q}`,
				tokenRound, tokenRound, pingScope, grantID)
		case "/connector/v1/channels/use":
			if authorization != fmt.Sprintf("Bearer access-%d", tokenRound) {
				t.Error("channel used a stale or a broader access token")
			}
			var fields map[string]string
			if json.Unmarshal(body, &fields) != nil || !threadID.MatchString(fields["channelKey"]) || len(fields) != 2 || fields["deviceId"] != device ||
				fields["channelKey"] == threadA || fields["channelKey"] == threadB {
				t.Error("missing opaque channel address")
			}
			key := fields["channelKey"]
			if channels[key] == "" {
				channels[key] = core.NewOperationID()
			}
			fmt.Fprintf(w, `{"outcome":"connected","channelId":%q,"device":{"deviceId":%q,"name":"Fixture"}}`, channels[key], device)
		case "/operations":
			if revoked {
				w.WriteHeader(http.StatusForbidden)
				io.WriteString(w, `{"outcome":"access_revoked"}`)
				return
			}
			if authorization != fmt.Sprintf("Bearer access-%d", tokenRound) {
				t.Error("status used a stale or broader access token")
			}
			var fields map[string]string
			if json.Unmarshal(body, &fields) != nil || fields["operation"] != "get_status" || !threadID.MatchString(fields["channelId"]) ||
				fields["deviceId"] != device || fields["context"] != "" || !threadID.MatchString(fields["requestId"]) {
				t.Error("status escaped the live channel")
			}
			fmt.Fprintf(w, `{"outcome":"ok","channelId":%q,"requestId":%q,"firmwareVersion":"fixture-1","uptimeMs":0}`, fields["channelId"], fields["requestId"])
		default:
			t.Errorf("ping-only login attempted another endpoint: %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer service.Close()
	put("ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: service.Certificate().Raw}))
	inst := &installation{installationConfig: installationConfig{
		Origin: service.URL, DeviceCodePath: "/device", TokenPath: "/token", RegistrationPath: "/register", OperationPath: "/operations",
		OwnerIntentPath: "/verify/{intentId}", ClientID: "fixture-client", Scope: "nearic:connector", InstallationID: "fixture-install", KeyID: "fixture-key",
	}, dir: dir}
	raw, err := json.Marshal(inst.installationConfig)
	if err != nil {
		t.Fatal(err)
	}
	put("installation.json", raw)
	ctx := context.Background()
	if err := PingLogin(ctx, io.Discard, dir); err != nil {
		t.Fatal(err)
	}
	_, _, fingerprint, err := inst.identity()
	if err != nil {
		t.Fatal(err)
	}
	call := func(name, thread string) toolsResult {
		return inst.executeOperation(ctx, verifiedOperation{
			name: name, thread: thread, args: map[string]string{"deviceId": device}, legacyStatus: true,
		}, "Run nearic login.")
	}
	assert := func(result toolsResult, want string) {
		t.Helper()
		if result.Outcome != want {
			t.Fatalf("outcome=%q, want %q", result.Outcome, want)
		}
	}
	assert(call(status, threadA), "channel_required")
	assert(call("nearic_prepare_bind", threadA), "authorization_required")
	connected := call(use, threadA)
	assert(connected, "connected")
	expire := func() {
		t.Helper()
		access, err := inst.loadPingGrant(fingerprint)
		if err != nil || access.ID != grantID {
			t.Fatal("no key-bound ping grant")
		}
		access.ExpiresAt = time.Now().Add(-time.Second)
		if err := inst.writePingGrant(access); err != nil {
			t.Fatal(err)
		}
	}
	expire()
	lock.Lock()
	droppedRefresh = 2
	lock.Unlock()
	assert(call(status, threadA), "transport_error")
	saved, err := inst.loadPingGrant(fingerprint)
	if err != nil || saved.RefreshToken != "refresh-1" || !threadID.MatchString(saved.RotationID) {
		t.Fatal("original credential and retry ID were not persisted")
	}
	// Simulate a new process using the same directory after both responses
	// were lost. The first request was committed at the service.
	inst, err = openInstallation(dir)
	if err != nil {
		t.Fatal(err)
	}
	assert(call(status, threadA), "ok")
	expire()

	var outcomes [2]toolsResult
	var group sync.WaitGroup
	group.Add(2)
	go func() {
		defer group.Done()
		outcomes[0] = call(status, threadA)
	}()
	go func() {
		defer group.Done()
		outcomes[1] = call(use, threadB)
	}()
	group.Wait()
	assert(outcomes[0], "ok")
	assert(outcomes[1], "connected")
	if outcomes[0].ChannelID != connected.ChannelID || outcomes[1].ChannelID == connected.ChannelID {
		t.Fatal("renewal changed or shared a conversation channel")
	}
	lock.Lock()
	if len(rotations) != 2 || refreshRequests != 4 || tokenRound != 3 {
		t.Error("concurrent calls performed more than one effective refresh")
	}
	revoked = true
	lock.Unlock()
	assert(call(status, threadA), "access_revoked")
	expire()
	// Existing broad access cannot silently replace a revoked ping grant.
	if err := inst.writeJSON("grant.json", grant{ID: "legacy-grant", Token: "legacy-access", Fingerprint: fingerprint,
		Origin: inst.Origin, InstallationID: inst.InstallationID, KeyID: inst.KeyID, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	assert(call(status, threadA), "authorization_required")
}
