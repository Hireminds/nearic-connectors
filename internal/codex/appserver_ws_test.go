package codex

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// testWSPeer is the server side of a WebSocket connection for tests.
type testWSPeer struct {
	conn    net.Conn
	br      *bufio.Reader
	writeMu sync.Mutex
}

// acceptTestWS performs the server half of the RFC 6455 handshake.
func acceptTestWS(conn net.Conn) (*testWSPeer, error) {
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(req.Header.Get("Upgrade"), "websocket") || req.Header.Get("Sec-WebSocket-Version") != "13" {
		_, _ = io.WriteString(conn, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
		return nil, errors.New("not a websocket upgrade")
	}
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " +
		wsAccept(req.Header.Get("Sec-WebSocket-Key")) + "\r\n\r\n"
	if _, err := io.WriteString(conn, resp); err != nil {
		return nil, err
	}
	return &testWSPeer{conn: conn, br: br}, nil
}

// writeFrame sends an unmasked server frame.
func (p *testWSPeer) writeFrame(fin bool, op byte, payload []byte) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	b0 := op
	if fin {
		b0 |= 0x80
	}
	header := []byte{b0}
	n := len(payload)
	switch {
	case n < 126:
		header = append(header, byte(n))
	case n <= 0xFFFF:
		header = append(header, 126, byte(n>>8), byte(n))
	default:
		header = append(header, 127)
		header = binary.BigEndian.AppendUint64(header, uint64(n))
	}
	_, err := p.conn.Write(append(header, payload...))
	return err
}

func (p *testWSPeer) sendJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return p.writeFrame(true, wsOpText, raw)
}

// readFrame reads one client frame and checks that it is masked.
func (p *testWSPeer) readFrame() (op byte, fin bool, payload []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(p.br, h[:]); err != nil {
		return
	}
	fin = h[0]&0x80 != 0
	op = h[0] & 0x0F
	if h[1]&0x80 == 0 {
		err = errors.New("client frame is not masked")
		return
	}
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(p.br, ext[:]); err != nil {
			return
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(p.br, ext[:]); err != nil {
			return
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if _, err = io.ReadFull(p.br, mask[:]); err != nil {
		return
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(p.br, payload); err != nil {
		return
	}
	for i := range payload {
		payload[i] ^= mask[i&3]
	}
	return
}

// readText returns the next text message, answering nothing else.
func (p *testWSPeer) readText() ([]byte, error) {
	for {
		op, _, payload, err := p.readFrame()
		if err != nil {
			return nil, err
		}
		switch op {
		case wsOpText:
			return payload, nil
		case wsOpClose:
			return nil, io.EOF
		}
	}
}

// shortSocketDir keeps unix socket paths below the 104-byte macOS limit.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "nx") // macOS TMPDIR can exceed the Unix socket path limit.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestWebSocketTransportFramingPingFragmentationAndLargeMessages(t *testing.T) {
	sock := filepath.Join(shortSocketDir(t), "ws.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	large := strings.Repeat("x", 70000) // forces a 64-bit length header
	medium := strings.Repeat("y", 300)  // 16-bit length header
	serverErr := make(chan error, 1)
	pongs := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		peer, err := acceptTestWS(conn)
		if err != nil {
			serverErr <- err
			return
		}
		// Two JSON lines in one Write must arrive as two text frames.
		for i := 0; i < 2; i++ {
			msg, err := peer.readText()
			if err != nil {
				serverErr <- err
				return
			}
			if strings.ContainsRune(string(msg), '\n') || !json.Valid(msg) {
				serverErr <- errors.New("client frame is not a single JSON object: " + string(msg))
				return
			}
		}
		big, err := peer.readText()
		if err != nil || len(big) < 70000 {
			serverErr <- errors.New("large client frame lost")
			return
		}
		_ = peer.writeFrame(true, wsOpPing, []byte("hb"))
		// A fragmented message with a control frame between fragments.
		_ = peer.writeFrame(false, wsOpText, []byte(`{"method":"frag","params":{"a":"`))
		_ = peer.writeFrame(true, wsOpPong, nil)
		_ = peer.writeFrame(true, wsOpContinuation, []byte(`b"}}`))
		_ = peer.sendJSON(map[string]any{"method": "medium", "params": map[string]any{"v": medium}})
		_ = peer.sendJSON(map[string]any{"method": "large", "params": map[string]any{"v": large}})
		op, _, payload, err := peer.readFrame()
		if err == nil && op == wsOpPong {
			pongs <- string(payload)
		}
		_ = peer.writeFrame(true, wsOpClose, []byte{0x03, 0xE8})
		_, _, _, _ = peer.readFrame() // echoed close
		serverErr <- nil
	}()

	tr, err := dialWebSocket(context.Background(), "unix", sock, "localhost", "/")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	if _, err := tr.Write([]byte("{\"id\":1,\"method\":\"a\"}\n{\"id\":2,\"method\":\"b\"}\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Write([]byte(`{"id":3,"params":"` + large + "\"}\n")); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(tr)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	var methods []string
	for scanner.Scan() {
		var msg struct {
			Method string `json:"method"`
			Params struct {
				A string `json:"a"`
				V string `json:"v"`
			} `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			t.Fatalf("invalid line %q: %v", scanner.Text(), err)
		}
		switch msg.Method {
		case "frag":
			if msg.Params.A != "b" {
				t.Fatalf("fragmented message reassembled wrong: %q", scanner.Text())
			}
		case "medium":
			if msg.Params.V != medium {
				t.Fatal("16-bit length message corrupted")
			}
		case "large":
			if msg.Params.V != large {
				t.Fatal("64-bit length message corrupted")
			}
		}
		methods = append(methods, msg.Method)
	}
	if scanner.Err() != nil {
		t.Fatalf("close frame must end the stream cleanly: %v", scanner.Err())
	}
	if strings.Join(methods, ",") != "frag,medium,large" {
		t.Fatalf("unexpected messages %v", methods)
	}
	select {
	case p := <-pongs:
		if p != "hb" {
			t.Fatalf("pong payload %q", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ping was not answered")
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

// startNDJSONEchoServer answers initialize on raw newline-delimited JSON and
// ignores everything else, like a plain JSON-RPC peer.
func startNDJSONEchoServer(t *testing.T, network, address string) net.Listener {
	t.Helper()
	ln, err := net.Listen(network, address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				scanner := bufio.NewScanner(conn)
				for scanner.Scan() {
					var req struct {
						ID     *int64 `json:"id"`
						Method string `json:"method"`
					}
					if json.Unmarshal(scanner.Bytes(), &req) != nil || req.ID == nil {
						continue
					}
					raw, _ := json.Marshal(map[string]any{"id": *req.ID, "result": map[string]any{"transport": "ndjson"}})
					_, _ = conn.Write(append(raw, '\n'))
				}
			}()
		}
	}()
	return ln
}

// startWSEchoServer answers every request with its transport name over WebSocket.
func startWSEchoServer(t *testing.T, network, address string) net.Listener {
	t.Helper()
	ln, err := net.Listen(network, address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				peer, err := acceptTestWS(conn)
				if err != nil {
					return
				}
				for {
					msg, err := peer.readText()
					if err != nil {
						return
					}
					var req struct {
						ID *int64 `json:"id"`
					}
					if json.Unmarshal(msg, &req) == nil && req.ID != nil {
						_ = peer.sendJSON(map[string]any{"id": *req.ID, "result": map[string]any{"transport": "websocket"}})
					}
				}
			}()
		}
	}()
	return ln
}

func roundTripTransport(t *testing.T, tr AppServerTransport) string {
	t.Helper()
	defer tr.Close()
	if _, err := tr.Write([]byte(`{"id":7,"method":"initialize","params":{}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(tr).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var reply struct {
		ID     int64 `json:"id"`
		Result struct {
			Transport string `json:"transport"`
		} `json:"result"`
	}
	if err := json.Unmarshal(line, &reply); err != nil || reply.ID != 7 {
		t.Fatalf("unexpected reply %q: %v", line, err)
	}
	return reply.Result.Transport
}

func TestDialAppServerURLSchemes(t *testing.T) {
	prev := wsHandshakeTimeout
	wsHandshakeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { wsHandshakeTimeout = prev })
	dir := shortSocketDir(t)
	ctx := context.Background()

	wsSock := filepath.Join(dir, "ws.sock")
	startWSEchoServer(t, "unix", wsSock)
	rawSock := filepath.Join(dir, "raw.sock")
	startNDJSONEchoServer(t, "unix", rawSock)
	wsTCP := startWSEchoServer(t, "tcp", "127.0.0.1:0")
	rawTCP := startNDJSONEchoServer(t, "tcp", "127.0.0.1:0")

	for _, tc := range []struct{ endpoint, want string }{
		{"ws+unix://" + wsSock, "websocket"},
		{"unix://" + wsSock, "websocket"},
		{"unix://" + rawSock, "ndjson"}, // no HTTP answer: raw fallback
		{"ws://" + wsTCP.Addr().String(), "websocket"},
		{"tcp://" + rawTCP.Addr().String(), "ndjson"},
	} {
		tr, err := dialAppServerURL(ctx, tc.endpoint)
		if err != nil {
			t.Fatalf("%s: %v", tc.endpoint, err)
		}
		if got := roundTripTransport(t, tr); got != tc.want {
			t.Fatalf("%s: transport %q, want %q", tc.endpoint, got, tc.want)
		}
	}
	// A strict WebSocket scheme never silently downgrades to raw JSON.
	if _, err := dialAppServerURL(ctx, "ws+unix://"+rawSock); err == nil {
		t.Fatal("ws+unix must fail against a raw JSON peer")
	} else {
		requireDeliveryReason(t, err, "codex_dial_failed")
	}
	_, err := dialAppServerURL(ctx, "unix://"+filepath.Join(dir, "missing.sock"))
	requireDeliveryReason(t, err, "codex_dial_failed")
}

func TestSpawnAppServerTransportDiscoversControlSocket(t *testing.T) {
	prev := wsHandshakeTimeout
	wsHandshakeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { wsHandshakeTimeout = prev })
	profile := shortSocketDir(t)
	t.Setenv("CODEX_HOME", profile)
	t.Setenv("NEARIC_CODEX_APP_SERVER_URL", "")
	bin := filepath.Join(profile, "codex")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '{\"id\":7,\"result\":{\"transport\":\"stdio\"}}'\nexec sleep 5\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NEARIC_CODEX_BIN", bin)
	ctx := context.Background()

	// No control socket: private stdio child.
	tr, err := SpawnAppServerTransport(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if !releasesWhenIdle(tr) {
		t.Fatal("stdio child must release its writer lock when idle")
	}
	if got := roundTripTransport(t, tr); got != "stdio" {
		t.Fatalf("expected stdio fallback, got %q", got)
	}

	// Live control socket: WebSocket to the shared owner.
	sockDir := filepath.Join(profile, "app-server-control")
	if err := os.MkdirAll(sockDir, 0700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(sockDir, "app-server-control.sock")
	ln := startWSEchoServer(t, "unix", sock)
	tr, err = SpawnAppServerTransport(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if releasesWhenIdle(tr) {
		t.Fatal("shared control socket must not be released on idle")
	}
	if got := roundTripTransport(t, tr); got != "websocket" {
		t.Fatalf("expected control socket, got %q", got)
	}

	// Stale socket file of a stopped daemon: fall back to stdio again.
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
	if _, err := os.Stat(sock); err != nil {
		t.Fatalf("stale socket must remain for this test: %v", err)
	}
	tr, err = SpawnAppServerTransport(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := roundTripTransport(t, tr); got != "stdio" {
		t.Fatalf("expected stdio after daemon stop, got %q", got)
	}

	// Without CODEX_HOME the default profile under HOME is used.
	t.Setenv("CODEX_HOME", "")
	t.Setenv("HOME", profile)
	if err := os.MkdirAll(filepath.Join(profile, ".codex", "app-server-control"), 0700); err != nil {
		t.Fatal(err)
	}
	homeSock := filepath.Join(profile, ".codex", "app-server-control", "app-server-control.sock")
	startWSEchoServer(t, "unix", homeSock)
	if got := appServerControlSocket(); got != homeSock {
		t.Fatalf("default control socket %q, want %q", got, homeSock)
	}
}
