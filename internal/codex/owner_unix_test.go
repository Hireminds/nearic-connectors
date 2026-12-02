//go:build linux || darwin

package codex

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOwnerLoginRenewsGrantWithoutAgentInstallation(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	put := func(name string, b []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(keyName, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}))
	var origin string
	sequence := 0
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/device":
			fmt.Fprintf(w, `{"device_code":"queue","user_code":"ABCD-EFGH","verification_uri":%q,"expires_in":30,"interval":1}`, origin+"/approve")
		case "/token":
			sequence++
			fmt.Fprintf(w, `{"access_token":"synthetic-user-token","token_type":"Bearer","expires_in":100,"scope":"nearic:connector","grantId":"grant-%d"}`, sequence)
		case "/register":
			if r.Header.Get("Signature") == "" {
				t.Error("owner registration lacks installation signature")
			}
			fmt.Fprintf(w, `{"outcome":"ok","grantId":"grant-%d","installationId":"fixture","keyId":"fixture"}`, sequence)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer s.Close()
	origin = s.URL
	put("ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}))
	cfg := installationConfig{Origin: origin, DeviceCodePath: "/device", TokenPath: "/token", RegistrationPath: "/register", OperationPath: "/operations", OwnerIntentPath: "/verify/{intentId}", ClientID: "fixture", Scope: "nearic:connector", InstallationID: "fixture", KeyID: "fixture"}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	put("installation.json", raw)
	for i := 1; i <= 2; i++ {
		var out bytes.Buffer
		if err := OwnerLogin(context.Background(), &out, dir); err != nil {
			t.Fatal(err)
		}
		var g grant
		inst, err := openInstallation(dir)
		if err != nil || inst.readJSON("grant.json", &g) != nil || g.ID != fmt.Sprintf("grant-%d", i) || !strings.Contains(out.String(), "Подключение Nearic авторизовано.") {
			t.Fatal("owner grant missing after login")
		}
	}
}
