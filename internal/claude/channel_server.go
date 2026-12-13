package claude

import (
	"bufio"
	"errors"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

// ChannelServer runs inside `nearic mcp` for an interactive Claude Code session. It
// advertises the claude/channel capability, registers a private per-conversation Unix
// socket and turns voice pushes from the voice bridge into notifications/claude/channel
// lines written through the MCP server's serialized stdout.
type ChannelServer struct {
	// Dir overrides the rendezvous directory (tests).
	Dir string
	// WatchInterval controls how often the socket path is re-validated.
	WatchInterval time.Duration

	getenv     func(string) string
	parentFlag func() string

	mu       sync.Mutex
	enabled  bool
	closed   bool
	notify   func(method string, params any) error
	convID   string
	ln       net.Listener
	path     string
	info     os.FileInfo
	nonce    string
	flag     string
	watching bool
	stop     chan struct{}
	conns    sync.WaitGroup
	active   map[net.Conn]struct{}
}

// NewChannelServer returns a channel server for one `nearic mcp` process.
func NewChannelServer() *ChannelServer {
	return &ChannelServer{
		WatchInterval: 3 * time.Second,
		getenv:        os.Getenv,
		parentFlag:    parentChannelFlag,
		stop:          make(chan struct{}),
		active:        make(map[net.Conn]struct{}),
	}
}

func (s *ChannelServer) dir() (string, error) {
	if s.Dir != "" {
		return s.Dir, nil
	}
	return defaultChannelDir()
}

// Initialize enables the channel only for Claude Code clients. Codex and other hosts
// receive the unchanged initialize result.
func (s *ChannelServer) Initialize(clientName string, notify func(method string, params any) error) (map[string]any, string) {
	if s == nil || notify == nil {
		return nil, ""
	}
	if strings.EqualFold(strings.TrimSpace(s.getenv(channelDisableEnv)), "off") {
		return nil, ""
	}
	if !strings.Contains(strings.ToLower(clientName), "claude") {
		return nil, ""
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ""
	}
	s.enabled = true
	s.notify = notify
	if s.flag == "" {
		s.flag = s.parentFlag()
	}
	if s.nonce == "" {
		s.nonce = newChannelNonce()
	}
	startWatch := !s.watching
	s.watching = true
	s.mu.Unlock()
	if startWatch {
		go s.watch()
	}
	if id := strings.TrimSpace(s.getenv(claudeSessionEnv)); id != "" {
		s.ObserveConversation("claude", id)
	}
	return map[string]any{ChannelCapability: map[string]any{}}, ChannelInstructions
}

// ObserveConversation binds the channel to the latest verified Claude conversation of
// this process; /clear or /resume inside the session moves it.
func (s *ChannelServer) ObserveConversation(platform, conversation string) {
	if s == nil || platform != "claude" {
		return
	}
	norm := strings.ToLower(strings.TrimSpace(conversation))
	if !claudeUUID.MatchString(norm) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.enabled || s.closed {
		return
	}
	if s.convID == norm && s.ln != nil {
		return
	}
	s.releaseLocked()
	s.convID = norm
	_ = s.bindLocked()
}

// Conversation reports the conversation the channel is registered for.
func (s *ChannelServer) Conversation() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.convID
}

// Close removes the socket (only if it is still ours) and stops accepting pushes.
func (s *ChannelServer) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.stop)
	s.releaseLocked()
	s.notify = nil
	for conn := range s.active {
		_ = conn.Close()
	}
	s.mu.Unlock()
	s.conns.Wait()
	return nil
}

func (s *ChannelServer) releaseLocked() {
	if s.ln != nil {
		_ = s.ln.Close()
		s.ln = nil
	}
	if s.path != "" && s.info != nil {
		if cur, err := os.Lstat(s.path); err == nil && os.SameFile(cur, s.info) {
			_ = os.Remove(s.path)
		}
	}
	s.path = ""
	s.info = nil
}

func (s *ChannelServer) bindLocked() error {
	dir, err := s.dir()
	if err != nil {
		return err
	}
	if err := ensurePrivateChannelDir(dir); err != nil {
		return err
	}
	path := channelSocketPath(dir, s.convID)
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return errUnsafeChannelDir
		}
		// The newest interactive process wins; a stale socket from a crashed process
		// is replaced the same way.
		_ = os.Remove(path)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	_ = os.Chmod(path, 0o600)
	info, err := os.Lstat(path)
	if err != nil {
		_ = ln.Close()
		return err
	}
	s.ln, s.path, s.info = ln, path, info
	go s.accept(ln)
	return nil
}

// watch re-validates the socket path: a deleted path is re-bound, a path taken over by
// a newer process is yielded and reclaimed only after that process removes it.
func (s *ChannelServer) watch() {
	interval := s.WatchInterval
	if interval <= 0 {
		interval = 3 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
		}
		s.mu.Lock()
		if s.closed || !s.enabled || s.convID == "" {
			s.mu.Unlock()
			continue
		}
		if s.ln != nil {
			cur, err := os.Lstat(s.path)
			switch {
			case errors.Is(err, os.ErrNotExist):
				s.releaseLocked()
				_ = s.bindLocked()
			case err == nil && !os.SameFile(cur, s.info):
				_ = s.ln.Close()
				s.ln, s.path, s.info = nil, "", nil
			}
		} else if dir, err := s.dir(); err == nil {
			if _, err := os.Lstat(channelSocketPath(dir, s.convID)); errors.Is(err, os.ErrNotExist) {
				_ = s.bindLocked()
			}
		}
		s.mu.Unlock()
	}
}

func (s *ChannelServer) accept(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.conns.Add(1)
		s.active[conn] = struct{}{}
		s.mu.Unlock()
		go func() {
			defer s.conns.Done()
			s.handle(conn)
			s.mu.Lock()
			delete(s.active, conn)
			s.mu.Unlock()
		}()
	}
}

func (s *ChannelServer) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), maxChannelFrame)
	for scanner.Scan() {
		reply := s.serveFrame(scanner.Bytes())
		frame, err := encodeChannelFrame(reply)
		if err != nil {
			return
		}
		if _, err := conn.Write(frame); err != nil {
			return
		}
	}
}

func (s *ChannelServer) serveFrame(raw []byte) channelReply {
	var req channelRequest
	if err := decodeStrict(raw, &req); err != nil {
		return channelReply{Error: "invalid_request"}
	}
	s.mu.Lock()
	convID, nonce, flag, notify, live := s.convID, s.nonce, s.flag, s.notify, s.ln != nil && !s.closed
	s.mu.Unlock()
	if !live || notify == nil {
		return channelReply{Error: "closed"}
	}
	switch req.Op {
	case "probe":
		return channelReply{OK: true, ConversationID: convID, PID: os.Getpid(), PPID: os.Getppid(), Nonce: nonce, ChannelFlag: flag}
	case "push":
		if !strings.EqualFold(strings.TrimSpace(req.ConversationID), convID) {
			return channelReply{Error: "conversation_mismatch"}
		}
		content := strings.TrimSpace(req.Content)
		if content == "" || len(content) > maxChannelContent || !validChannelMeta(req.Meta) {
			return channelReply{Error: "invalid_request"}
		}
		if err := notify(ChannelNotificationMethod, ChannelNotificationParams{Content: content, Meta: req.Meta}); err != nil {
			return channelReply{Error: "write_failed"}
		}
		return channelReply{OK: true, ConversationID: convID, Nonce: nonce}
	default:
		return channelReply{Error: "invalid_request"}
	}
}
