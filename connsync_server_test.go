package memcache

import (
	"bytes"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// trackedConn is the client end of a TestConnSyncReplay connection. It
// records whether the pool closed it, that is destroyed the connection.
type trackedConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *trackedConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// scriptedServer answers the requests on one connection as the scenario
// says. It reads in its own goroutine, as a socket buffer would, so that the
// client can write while the server waits to write.
type scriptedServer struct {
	r      *replay
	conn   net.Conn
	queue  chan []int // the ids of the requests of one arrival, 0 for an mn
	busy   atomic.Bool
	closed atomic.Bool
}

func (s *scriptedServer) read() {
	defer close(s.queue)
	var pending []byte
	buf := make([]byte, 64<<10)
	for {
		n, err := s.conn.Read(buf)
		if err != nil {
			return
		}
		pending = append(pending, buf[:n]...)
		var ids []int
		for {
			id, rest, ok := parseRequestID(pending)
			if !ok {
				break
			}
			ids, pending = append(ids, id), rest
		}
		if len(ids) > 0 {
			s.queue <- ids
		}
	}
}

// parseRequestID reads one request off buf: its id, from the key "k<id>".
func parseRequestID(buf []byte) (int, []byte, bool) {
	line, rest, ok := bytes.Cut(buf, []byte("\r\n"))
	if !ok {
		return 0, buf, false
	}
	fields := strings.Fields(string(line))
	if fields[0] == "mn" {
		return 0, rest, true
	}
	if fields[0] == "ms" {
		size, _ := strconv.Atoi(fields[2])
		if len(rest) < size+2 {
			return 0, buf, false
		}
		rest = rest[size+2:]
	}
	id, _ := strconv.Atoi(fields[1][1:])
	return id, rest, true
}

func (s *scriptedServer) serve() {
	for ids := range s.queue {
		s.busy.Store(true)
		if !s.perform(s.plan(ids)) {
			s.closed.Store(true)
			s.busy.Store(false)
			_ = s.conn.Close()
			return
		}
		s.busy.Store(false)
	}
}

type serverStep struct {
	data   string
	pause  bool // wait past the client's deadline first
	hangUp bool
}

func replyLine(code string, id int) string {
	if code == "VA" {
		return fmt.Sprintf("VA %d O%d\r\n%s\r\n", len(replayValue(id)), id, replayValue(id))
	}
	return fmt.Sprintf("%s O%d\r\n", code, id)
}

// injectedReplies answer the command lines of an ms value: they answer no
// request, so they carry no opaque.
var injectedReplies = map[string]string{"VA": "VA 3\r\ninj\r\n", "HD": "HD\r\n", "MN": "MN\r\n", "ERROR": "ERROR\r\n"}

func (s *scriptedServer) plan(ids []int) []serverStep {
	var steps []serverStep
	for _, id := range ids {
		if id == 0 {
			steps = append(steps, serverStep{data: "MN\r\n"})
			continue
		}
		q := s.r.sc.request(id)
		switch q.b.kind {
		case replyCode:
			if !q.shape.suppressed(q.b.code) {
				steps = append(steps, serverStep{data: replyLine(q.b.code, id)})
			}
		case replyServerError:
			steps = append(steps, serverStep{data: "SERVER_ERROR out of memory storing object\r\n"})
		case replyClientError:
			steps = append(steps, serverStep{data: "CLIENT_ERROR bad command line format\r\n"})
		case replyServerErrorClose:
			return append(steps, serverStep{data: "SERVER_ERROR out of memory reading request\r\n", hangUp: true})
		case replyHangUp:
			return append(steps, serverStep{hangUp: true})
		case replyTruncated:
			line := replyLine(q.shape.codes[0], id)
			return append(steps, serverStep{data: line[:len(line)-2], hangUp: true})
		case replyLate:
			steps = append(steps, serverStep{data: replyLine(q.shape.codes[0], id), pause: true})
		case replyValueRun:
			steps = append(steps, serverStep{data: "CLIENT_ERROR options flags are too long\r\n"})
			for _, inj := range q.b.inj {
				steps = append(steps, serverStep{data: injectedReplies[inj]})
			}
		}
	}
	if replySplit(s.r.split.Load()) == splitStray {
		steps = append(steps, serverStep{data: "EN\r\n"})
	}
	return steps
}

// perform writes the steps' replies: each in its own write when they come
// apart, else merged up to a pause or a hang-up. It returns false once the
// connection is gone.
func (s *scriptedServer) perform(steps []serverStep) bool {
	apart := replySplit(s.r.split.Load()) == splitApart
	var out strings.Builder
	flush := func() bool {
		if out.Len() == 0 {
			return true
		}
		_, err := s.conn.Write([]byte(out.String()))
		s.r.mu.Lock()
		if err != nil {
			s.r.wire = append(s.r.wire, strconv.Quote(out.String())+"(never read)")
		} else {
			s.r.wire = append(s.r.wire, strconv.Quote(out.String()))
		}
		s.r.mu.Unlock()
		if err == nil && apart {
			s.r.reads.Add(1)
		}
		out.Reset()
		return err == nil
	}
	for _, st := range steps {
		if st.pause {
			if !flush() {
				return false
			}
			time.Sleep(replayLateDelay)
		}
		out.WriteString(st.data)
		if apart || st.hangUp {
			if !flush() || st.hangUp {
				return false
			}
		}
	}
	return flush()
}
