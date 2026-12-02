package codex

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

func TestSameAddressInDistinctNativeAndDedicatedProfiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := context.Background()
	db, err := core.OpenRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := "00000000-0000-4000-8000-000000000001"
	var scopes []string
	for _, host := range []agentHost{
		{Platform: "codex"}, {Platform: "codex", ProfileDirectory: "/profiles/a"}, {Platform: "codex", ProfileDirectory: "/profiles/b"},
		{Platform: "claude", Profile: "work", ProfileDirectory: "/profiles/a"}, {Platform: "claude", Profile: "work", ProfileDirectory: "/profiles/b"},
		{Platform: "opencode", Profile: "http://127.0.0.1:4001"}, {Platform: "opencode", Profile: "http://127.0.0.1:4002"},
	} {
		scopes = append(scopes, host.namespace())
	}
	if scopes[0] != "" {
		t.Fatal("default Codex namespace changed")
	}
	scopes = append(scopes, "claude:/profiles/a", "codex:/profiles/a", "opencode:http://127.0.0.1:4001")
	keys := map[string]bool{}
	for _, scope := range scopes {
		a := core.RouteAddress{Origin: "https://example.invalid", Installation: "test", Fingerprint: "fixture", Namespace: scope, Native: id}
		key, err := a.Key(ctx, db, true)
		if err != nil || keys[key] {
			t.Fatalf("alias for %q: %s, %v", scope, key, err)
		}
		keys[key] = true
		again, err := a.Key(ctx, db, false)
		if err != nil || again != key {
			t.Fatalf("lost %q", scope)
		}
	}
	if err := serveSessionChannel(ctx, nil, io.Discard, "test", scopes[1], id, nil); err == nil {
		t.Fatal("dedicated source admitted native namespace")
	}
}

func TestAgentChecksEnrolledListener(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "http://" + ln.Addr().String()
	if !ownsEndpoint(os.Getpid(), endpoint) || ownsEndpoint(os.Getpid(), "https://"+ln.Addr().String()) ||
		ownsEndpoint(os.Getpid(), endpoint+"/workspace") {
		t.Fatal("listener ownership or endpoint validation")
	}
	ln.Close()
	if ownsEndpoint(os.Getpid(), endpoint) {
		t.Fatal("closed endpoint still admitted")
	}
}

func TestAgentRejectsForgedParentAndInheritedStdio(t *testing.T) {
	const childFlag = "NEARIC_NATIVE_ADMISSION_TEST"
	if dir := os.Getenv(childFlag); dir != "" {
		if RunAgent(context.Background(), os.Stdin, os.Stdout, "test", []string{"mcp-agent", dir}) != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, keyName), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: priv}), 0600); err != nil {
		t.Fatal(err)
	}
	// A subprocess launched directly by this test binary is the enrolled
	// synthetic host's MCP child. A shell with the same argv/env is outside it.
	// TestNativeHostFixture owns both ends of the child pipes. Keeping the
	// actual launcher separate ensures its startup profile is visible in /proc.
	parent := exec.Command(exe, "-test.run=^TestNativeHostFixture$")
	parent.Env = append(os.Environ(), "NEARIC_NATIVE_HOST_FIXTURE="+dir, "CODEX_HOME="+dir, childFlag+"=")
	if output, err := parent.CombinedOutput(); err != nil {
		t.Fatalf("synthetic host: %v, %s", err, output)
	}
}

func TestNativeHostFixture(t *testing.T) {
	dir := os.Getenv("NEARIC_NATIVE_HOST_FIXTURE")
	if dir == "" {
		t.Skip("synthetic host helper")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := installationConfig{Origin: "https://example.invalid", DeviceCodePath: "/device", TokenPath: "/token", RegistrationPath: "/register", OperationPath: "/operations", OwnerIntentPath: "/verify/{intentId}", ClientID: "fixture", Scope: "nearic:connector", InstallationID: "fixture", KeyID: "fixture"}
	config.AgentHosts = []agentHost{{Platform: "codex", Executable: exe, ProfileDirectory: dir}}
	alternate := t.TempDir()
	sameExecutable, _ := os.Stat(exe)
	enrolled := &installation{installationConfig: installationConfig{AgentHosts: []agentHost{
		{Platform: "codex", Executable: exe, ProfileDirectory: alternate}, config.AgentHosts[0],
	}}}
	host, ok := enrolled.agentForExecutable(os.Getpid(), sameExecutable)
	if !ok || host.ProfileDirectory != dir {
		t.Fatal("same executable matched another profile")
	}
	data, _ := json.Marshal(config)
	if err := os.WriteFile(filepath.Join(dir, "installation.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	raw := `{"id":1,"method":"tools/call","params":{"name":"nearic_use","_meta":{"threadId":"00000000-0000-4000-8000-000000000001"},"arguments":{}}}` + "\n"
	for _, tc := range []struct{ name, want string }{{"owned pipes", "authorization_required"}, {"inherited pipe", "context_unverified"}, {"foreign executable", "context_unverified"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAgentRejectsForgedParentAndInheritedStdio$")
		cmd.Env = append(os.Environ(), "NEARIC_NATIVE_ADMISSION_TEST="+dir)
		if tc.name == "foreign executable" {
			config.AgentHosts[0].Executable = "/bin/sh"
			data, _ = json.Marshal(config)
			if err := os.WriteFile(filepath.Join(dir, "installation.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		var out io.Reader
		if tc.name == "inherited pipe" {
			tmp, err := os.CreateTemp(dir, "foreign-stdout")
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stdout = tmp
			out = tmp
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			io.WriteString(in, raw)
			in.Close()
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			tmp.Seek(0, 0)
			defer tmp.Close()
		} else {
			out, err = cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			io.WriteString(in, raw)
		}
		got, _ := decodeToolResult(t, json.NewDecoder(out))
		if got.Outcome != tc.want {
			t.Fatalf("%s: %q, want %q", tc.name, got.Outcome, tc.want)
		}
		if tc.name != "inherited pipe" {
			in.Close()
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
		}
		cancel()
	}
}
