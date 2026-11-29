// codex-context-probe connects a synthetic Codex tool call to the binding core.
// Its endpoint and credential format are for the local contract fixture.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

const endpoint = "https://nearic.fixture.test/connector/v1/operation"
const components = `("@method" "@target-uri" "content-digest" "content-type" "authorization")`
const toolName = "verify_nearic_context"

var threadID = regexp.MustCompile(`^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$`)

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		Protocol string                     `json:"protocolVersion"`
		Name     string                     `json:"name"`
		Args     map[string]json.RawMessage `json:"arguments"`
		Meta     struct {
			ThreadID string `json:"threadId"`
		} `json:"_meta"`
	} `json:"params"`
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: codex-context-probe FIXTURE_DIRECTORY REQUEST_ID")
		os.Exit(2)
	}
	client, err := bindingClient(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "synthetic fixture unavailable")
		os.Exit(1)
	}
	scanner := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var call request
		if json.Unmarshal(scanner.Bytes(), &call) != nil || len(call.ID) == 0 {
			continue
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": call.ID}
		switch call.Method {
		case "initialize":
			reply["result"] = map[string]any{
				"protocolVersion": call.Params.Protocol, "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]string{"name": "nearic-context-probe", "version": "0.1.0"},
			}
		case "tools/list":
			reply["result"] = map[string]any{"tools": []any{map[string]any{
				"name": toolName, "description": "Verify the synthetic conversation with the local Nearic test fixture. Takes no arguments.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
			}}}
		case "tools/call":
			reply["result"] = checkContext(client, call, os.Args[2])
		default:
			reply["error"] = map[string]any{"code": -32601, "message": "Method not found"}
		}
		if encoder.Encode(reply) != nil {
			os.Exit(1)
		}
	}
	if scanner.Err() != nil {
		os.Exit(1)
	}
}

func checkContext(client *core.BindingClient, call request, id string) map[string]any {
	ok := false
	if call.Params.Name == toolName && len(call.Params.Args) == 0 && threadID.MatchString(call.Params.Meta.ThreadID) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		result, err := client.PrepareBinding(ctx, core.BindingSource{
			Client: "codex", InstallationID: "install-a", ThreadID: call.Params.Meta.ThreadID,
		}, id, core.BindingSelection{DeviceID: "box-demo"})
		ok = err == nil && result.Outcome == core.BindingOK
		if err != nil {
			fmt.Fprintln(os.Stderr, "synthetic HTTPS exchange:", err)
		}
	} else {
		fmt.Fprintln(os.Stderr, "synthetic call missing verified context or has arguments")
	}
	message := "NEARIC_CONTEXT_REJECTED"
	if ok {
		message = "NEARIC_CONTEXT_VERIFIED"
	}
	return map[string]any{"isError": !ok, "content": []any{map[string]string{"type": "text", "text": message}}}
}

func bindingClient(dir string) (*core.BindingClient, error) {
	keyPEM, err := os.ReadFile(filepath.Join(dir, "signer.pem"))
	if err != nil {
		return nil, err
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, errors.New("invalid fixture key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("fixture key must be Ed25519")
	}
	certificate, err := os.ReadFile(filepath.Join(dir, "public.pem"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certificate) {
		return nil, errors.New("invalid fixture certificate")
	}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, "https.sock"))
		},
	}
	client := core.NewBindingClient(&http.Client{Transport: transport}, func(ctx context.Context, operation core.BindingRequest) (*http.Request, error) {
		return sign(ctx, key, operation)
	})
	return client, nil
}

func sign(ctx context.Context, key ed25519.PrivateKey, operation core.BindingRequest) (*http.Request, error) {
	body, err := operation.Payload()
	if err != nil {
		return nil, err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256(body)
	digest := "sha-256=:" + base64.StdEncoding.EncodeToString(hash[:]) + ":"
	const grant = "Bearer nearic-fixture-grant-a"
	now := time.Now().Unix()
	params := fmt.Sprintf(`%s;created=%d;expires=%d;nonce="%s";keyid="install-key-a";tag="nearic-context-v1"`,
		components, now, now+60, base64.RawURLEncoding.EncodeToString(nonce[:]))
	base := fmt.Sprintf("\"@method\": POST\n\"@target-uri\": %s\n\"content-digest\": %s\n\"content-type\": application/json\n\"authorization\": %s\n\"@signature-params\": %s",
		endpoint, digest, grant, params)
	req.Header.Set("Authorization", grant)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Digest", digest)
	req.Header.Set("Signature-Input", "sig1="+params)
	req.Header.Set("Signature", "sig1=:"+base64.StdEncoding.EncodeToString(ed25519.Sign(key, []byte(base)))+":")
	return req, nil
}
