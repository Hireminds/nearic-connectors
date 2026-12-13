package codex

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Codex App Server speaks WebSocket on `--listen unix://PATH`, on `ws://IP:PORT`
// and on the shared app-server-control.sock of `codex app-server daemon`.
// Every WebSocket message carries exactly one JSON-RPC object. The adapter
// itself works with newline-delimited JSON, so this transport converts between
// the two framings.

const (
	wsOpContinuation = 0x0
	wsOpText         = 0x1
	wsOpBinary       = 0x2
	wsOpClose        = 0x8
	wsOpPing         = 0x9
	wsOpPong         = 0xA

	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	// Codex advertises a 16 MiB unfragmented limit. Allow assembled
	// fragmented messages up to twice that before treating the peer as broken.
	wsMaxMessageBytes = 32 << 20
)

// errNotWebSocket marks an endpoint that did not answer the HTTP Upgrade at
// all. Only such endpoints may be retried as raw newline-delimited JSON.
var errNotWebSocket = errors.New("endpoint did not answer the WebSocket upgrade")

// wsHandshakeTimeout bounds the HTTP Upgrade. Tests shorten it.
var wsHandshakeTimeout = 2 * time.Second

type wsTransport struct {
	conn net.Conn
	br   *bufio.Reader

	writeMu sync.Mutex
	readMu  sync.Mutex
	pending []byte

	closeOnce sync.Once
}

func newWSKey() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw[:]), nil
}

func wsAccept(key string) string {
	sum := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// upgradeWebSocket performs the RFC 6455 client handshake on an already
// connected stream. It owns conn only on success.
func upgradeWebSocket(ctx context.Context, conn net.Conn, host, path string) (*wsTransport, error) {
	if host == "" {
		host = "localhost"
	}
	if path == "" {
		path = "/"
	}
	key, err := newWSKey()
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wsHandshakeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 64*1024)
	head, err := br.Peek(5)
	if err != nil || string(head) != "HTTP/" {
		// Timeout, EOF or a non-HTTP reply (for example a raw JSON-RPC peer).
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", errNotWebSocket, err)
	}
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols ||
		!strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		resp.Header.Get("Sec-WebSocket-Accept") != wsAccept(key) {
		return nil, fmt.Errorf("websocket upgrade rejected with HTTP %d", resp.StatusCode)
	}
	_ = conn.SetDeadline(time.Time{})
	return &wsTransport{conn: conn, br: br}, nil
}

// Write sends every newline-terminated JSON object in p as one text frame.
func (w *wsTransport) Write(p []byte) (int, error) {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	rest := p
	for len(rest) > 0 {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i], rest[i+1:]
		} else {
			rest = nil
		}
		line = bytes.TrimRight(line, "\r")
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if err := w.writeFrameLocked(wsOpText, line); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (w *wsTransport) writeFrameLocked(op byte, payload []byte) error {
	header := make([]byte, 0, 14)
	header = append(header, 0x80|op)
	n := len(payload)
	switch {
	case n < 126:
		header = append(header, 0x80|byte(n))
	case n <= 0xFFFF:
		header = append(header, 0x80|126, byte(n>>8), byte(n))
	default:
		header = append(header, 0x80|127)
		header = binary.BigEndian.AppendUint64(header, uint64(n))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	header = append(header, mask[:]...)
	frame := make([]byte, len(header)+n)
	copy(frame, header)
	for i, b := range payload {
		frame[len(header)+i] = b ^ mask[i&3]
	}
	_, err := w.conn.Write(frame)
	return err
}

func (w *wsTransport) writeControl(op byte, payload []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(time.Second))
	defer w.conn.SetWriteDeadline(time.Time{})
	return w.writeFrameLocked(op, payload)
}

// Read yields complete JSON messages, each terminated by a newline.
func (w *wsTransport) Read(p []byte) (int, error) {
	w.readMu.Lock()
	defer w.readMu.Unlock()
	for len(w.pending) == 0 {
		msg, err := w.readMessage()
		if err != nil {
			return 0, err
		}
		if len(bytes.TrimSpace(msg)) == 0 {
			continue
		}
		if msg[len(msg)-1] != '\n' {
			msg = append(msg, '\n')
		}
		w.pending = msg
	}
	n := copy(p, w.pending)
	w.pending = w.pending[n:]
	return n, nil
}

func (w *wsTransport) readFrame() (fin bool, op byte, payload []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(w.br, h[:]); err != nil {
		return
	}
	fin = h[0]&0x80 != 0
	if h[0]&0x70 != 0 {
		err = errors.New("websocket: unexpected reserved bits")
		return
	}
	op = h[0] & 0x0F
	masked := h[1]&0x80 != 0
	length := uint64(h[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(w.br, ext[:]); err != nil {
			return
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(w.br, ext[:]); err != nil {
			return
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if op >= wsOpClose && (length > 125 || !fin) {
		err = errors.New("websocket: invalid control frame")
		return
	}
	if length > wsMaxMessageBytes {
		err = errors.New("websocket: message too large")
		return
	}
	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(w.br, mask[:]); err != nil {
			return
		}
	}
	payload = make([]byte, length)
	if _, err = io.ReadFull(w.br, payload); err != nil {
		return
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	return
}

func (w *wsTransport) readMessage() ([]byte, error) {
	var message []byte
	inMessage := false
	for {
		fin, op, payload, err := w.readFrame()
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				err = io.EOF
			}
			return nil, err
		}
		switch op {
		case wsOpPing:
			if err := w.writeControl(wsOpPong, payload); err != nil {
				return nil, err
			}
			continue
		case wsOpPong:
			continue
		case wsOpClose:
			// Echo the status code and report a clean end of stream.
			code := payload
			if len(code) > 2 {
				code = code[:2]
			}
			_ = w.writeControl(wsOpClose, code)
			return nil, io.EOF
		case wsOpText, wsOpBinary:
			if inMessage {
				return nil, errors.New("websocket: new message inside fragmented message")
			}
			inMessage = true
			message = append(message[:0], payload...)
		case wsOpContinuation:
			if !inMessage {
				return nil, errors.New("websocket: unexpected continuation frame")
			}
			if len(message)+len(payload) > wsMaxMessageBytes {
				return nil, errors.New("websocket: message too large")
			}
			message = append(message, payload...)
		default:
			return nil, fmt.Errorf("websocket: unsupported opcode %d", op)
		}
		if fin {
			return message, nil
		}
	}
}

func (w *wsTransport) Close() error {
	var err error
	w.closeOnce.Do(func() {
		// Best effort: never wait behind a writer blocked on a stalled peer.
		if w.writeMu.TryLock() {
			_ = w.conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
			_ = w.writeFrameLocked(wsOpClose, []byte{0x03, 0xE8}) // 1000 normal closure
			w.writeMu.Unlock()
		}
		err = w.conn.Close()
	})
	return err
}

// dialWebSocket connects network/address and performs the upgrade.
func dialWebSocket(ctx context.Context, network, address, host, path string) (*wsTransport, error) {
	var d net.Dialer
	dialCtx, cancel := context.WithTimeout(ctx, wsHandshakeTimeout)
	defer cancel()
	conn, err := d.DialContext(dialCtx, network, address)
	if err != nil {
		return nil, err
	}
	tr, err := upgradeWebSocket(ctx, conn, host, path)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return tr, nil
}
