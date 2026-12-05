package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

func serviceClient(path string) (*http.Client, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if path != "" {
		pem, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("invalid Nearic CA file")
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = cfg
	transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		// Read the transport config after net/http has configured ALPN.
		d := tls.Dialer{Config: transport.TLSClientConfig}
		return firstTLS(ctx, 900*time.Millisecond, func(ctx context.Context) (net.Conn, error) {
			return d.DialContext(ctx, network, addr)
		})
	}
	return &http.Client{Transport: transport}, nil
}

// A stalled flow can lose every retransmission. Keep slow handshakes alive,
// but try fresh sockets before the shared HTTP deadline. Only the winning
// connection reaches net/http, so even signed POSTs are dispatched once.
func firstTLS(parent context.Context, interval time.Duration, dial func(context.Context) (net.Conn, error)) (net.Conn, error) {
	// net/http may detach dials from the request deadline for connection reuse.
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	type result struct {
		conn net.Conn
		err  error
	}
	ready := make(chan result)
	start := func() {
		go func() {
			conn, err := dial(ctx)
			select {
			case ready <- result{conn, err}:
			case <-ctx.Done():
				if conn != nil {
					conn.Close()
				}
			}
		}()
	}
	start()
	timer := time.NewTimer(interval)
	defer timer.Stop()
	attempts, pending := 1, 1
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case r := <-ready:
			pending--
			// A failed extra socket must not preempt a viable slow one.
			// Always surface certificate rejection immediately.
			var verification *tls.CertificateVerificationError
			if r.err == nil || pending == 0 || errors.As(r.err, &verification) {
				return r.conn, r.err
			}
		case <-timer.C:
			start()
			attempts++
			pending++
			if attempts < 4 {
				timer.Reset(interval)
			}
		}
	}
}
