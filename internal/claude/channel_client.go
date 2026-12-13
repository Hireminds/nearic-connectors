package claude

import (
	"bufio"
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
)

// channelEndpoint is one short-lived connection from the voice bridge to the live
// `nearic mcp` of an interactive Claude Code session.
type channelEndpoint struct {
	conn   net.Conn
	reader *bufio.Reader
	info   channelReply
	convID string
}

// dialChannel connects to the conversation's socket and probes it within timeout. A
// socket left by a crashed process is unlinked when nothing listens on it any more.
func dialChannel(dir, convID string, timeout time.Duration) (*channelEndpoint, error) {
	norm := strings.ToLower(strings.TrimSpace(convID))
	if dir == "" || !claudeUUID.MatchString(norm) {
		return nil, errChannelUnavailable
	}
	if err := checkPrivateChannelDir(dir); err != nil {
		return nil, errChannelUnavailable
	}
	path := channelSocketPath(dir, norm)
	before, err := os.Lstat(path)
	if err != nil || !ownedSocket(before) {
		return nil, errChannelUnavailable
	}
	if timeout <= 0 {
		timeout = 100 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	conn, err := net.DialTimeout("unix", path, timeout)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) {
			if after, serr := os.Lstat(path); serr == nil && os.SameFile(before, after) {
				_ = os.Remove(path)
			}
		}
		return nil, errChannelUnavailable
	}
	_ = conn.SetDeadline(deadline)
	ep := &channelEndpoint{conn: conn, reader: bufio.NewReaderSize(conn, 4096), convID: norm}
	reply, err := ep.roundTrip(channelRequest{Op: "probe"})
	if err != nil || !reply.OK || !strings.EqualFold(reply.ConversationID, norm) {
		_ = conn.Close()
		return nil, errChannelUnavailable
	}
	ep.info = reply
	return ep, nil
}

func (e *channelEndpoint) roundTrip(req channelRequest) (channelReply, error) {
	frame, err := encodeChannelFrame(req)
	if err != nil {
		return channelReply{}, err
	}
	if _, err := e.conn.Write(frame); err != nil {
		return channelReply{}, err
	}
	line, err := e.reader.ReadSlice('\n')
	if err != nil {
		return channelReply{}, err
	}
	var reply channelReply
	if err := decodeStrict(line, &reply); err != nil {
		return channelReply{}, err
	}
	return reply, nil
}

func (e *channelEndpoint) push(content string, meta map[string]string) error {
	reply, err := e.roundTrip(channelRequest{Op: "push", ConversationID: e.convID, Content: content, Meta: meta})
	if err != nil {
		return err
	}
	if !reply.OK {
		return errors.New("claude channel push rejected: " + reply.Error)
	}
	return nil
}

func (e *channelEndpoint) close() {
	if e != nil && e.conn != nil {
		_ = e.conn.Close()
	}
}
