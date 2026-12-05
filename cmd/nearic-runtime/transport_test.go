package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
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

func TestStalledHandshake(t *testing.T) {
	var handshakes, posts atomic.Int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		b, _ := io.ReadAll(r.Body)
		if string(b) != "once" || r.ProtoMajor != 2 {
			t.Errorf("unexpected request %s over %s", b, r.Proto)
		}
	}))
	s.EnableHTTP2 = true
	blocked := make(chan struct{})
	s.TLS = &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		if handshakes.Add(1) == 1 {
			select {
			case <-blocked:
			case <-h.Context().Done():
			}
		}
		return nil, nil
	}}
	s.StartTLS()
	defer s.Close()
	defer close(blocked)
	c := testClient(t, s)
	resp, err := c.Post(s.URL, "text/plain", strings.NewReader("once"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if posts.Load() != 1 || handshakes.Load() != 2 {
		t.Fatalf("posts=%d handshakes=%d", posts.Load(), handshakes.Load())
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
	_, err = c.Get(s.URL)
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) || n.Load() != 1 {
		t.Fatalf("handshakes=%d error=%v", n.Load(), err)
	}
}

func TestBoundedDialsAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{}, 10)
	stopped := make(chan struct{}, 10)
	done := make(chan error, 1)
	go func() {
		_, err := firstTLS(ctx, time.Millisecond, func(ctx context.Context) (net.Conn, error) {
			started <- struct{}{}
			<-ctx.Done()
			stopped <- struct{}{}
			return nil, ctx.Err()
		})
		done <- err
	}()
	for i := 0; i < 4; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("missing attempt")
		}
	}
	select {
	case <-started:
		t.Fatal("unbounded attempts")
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("leaked attempt")
		}
	}
}

func TestSlowOriginalCanWinAndLateSocketCloses(t *testing.T) {
	first, peer := net.Pipe()
	defer peer.Close()
	late, other := net.Pipe()
	defer other.Close()
	second := make(chan struct{})
	var n atomic.Int32
	got, err := firstTLS(context.Background(), 20*time.Millisecond, func(ctx context.Context) (net.Conn, error) {
		switch n.Add(1) {
		case 1:
			<-second
			return first, nil
		case 2:
			close(second)
			<-ctx.Done()
			return late, nil
		default:
			<-ctx.Done()
			return nil, ctx.Err()
		}
	})
	if err != nil || got != first {
		t.Fatalf("original lost: %v", err)
	}
	got.Close()
	other.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := other.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("late socket left open: %v", err)
	}
}

func TestFailedExtraSocketDoesNotInterruptOriginal(t *testing.T) {
	first, peer := net.Pipe()
	defer peer.Close()
	defer first.Close()
	var n atomic.Int32
	got, err := firstTLS(context.Background(), 10*time.Millisecond, func(ctx context.Context) (net.Conn, error) {
		if n.Add(1) == 1 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(60 * time.Millisecond):
				return first, nil
			}
		}
		return nil, io.EOF
	})
	if err != nil || got != first {
		t.Fatalf("original interrupted: %v", err)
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
