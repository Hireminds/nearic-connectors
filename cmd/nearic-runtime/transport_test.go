package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testClient(t *testing.T, server *httptest.Server) *http.Client {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := serviceClient(path)
	if err != nil {
		t.Fatal(err)
	}
	c.Timeout = 4 * time.Second
	t.Cleanup(c.CloseIdleConnections)
	return c
}

func TestSlowHandshakeUsesOneConnection(t *testing.T) {
	var handshakes atomic.Int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	s.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		handshakes.Add(1)
		time.Sleep(1200 * time.Millisecond)
		return nil, nil
	}}
	s.StartTLS()
	defer s.Close()
	resp, err := testClient(t, s).Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if n := handshakes.Load(); n != 1 {
		t.Fatalf("got %d TLS handshakes for one request", n)
	}
}

func TestCertificateFailure(t *testing.T) {
	var n atomic.Int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected HTTP request") }))
	s.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) { n.Add(1); return nil, nil }}
	s.StartTLS()
	defer s.Close()
	c, err := serviceClient("")
	if err != nil {
		t.Fatal(err)
	}
	if c == nil {
		c = http.DefaultClient
	}
	_, err = c.Get(s.URL)
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) || n.Load() != 1 {
		t.Fatalf("handshakes=%d error=%v", n.Load(), err)
	}
}

func TestLostHTTPResponseDoesNotRepeatPost(t *testing.T) {
	var posts atomic.Int32
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		panic(http.ErrAbortHandler)
	}))
	defer s.Close()
	_, err := testClient(t, s).Post(s.URL, "text/plain", strings.NewReader("once"))
	if err == nil || posts.Load() != 1 {
		t.Fatalf("posts=%d error=%v", posts.Load(), err)
	}
}
