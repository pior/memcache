package testutils

import (
	"bytes"
	"net"
	"time"
)

// ConnectionMock is a mock implementation of net.Conn for testing.
//
// Each argument of NewConnectionMock is one reply. A read gets the next one
// only once the previous one was read in full, as from a server that answers
// one request at a time: a read never returns two replies at once, so bytes
// left in the client's buffer after a reply mean it is out of step, not that
// the mock delivered the next operation's reply early. An argument may hold
// several replies when a test needs them to arrive together.
type ConnectionMock struct {
	readBuf   *bytes.Buffer
	writeBuf  *bytes.Buffer
	responses []string // every reply, in order
	next      int      // index in responses of the next reply to read
	cycling   bool     // Enable automatic response cycling for benchmarks
}

// NewConnectionMock creates a mock connection that answers each operation with
// the next of responses (see ConnectionMock).
func NewConnectionMock(responses ...string) *ConnectionMock {
	return &ConnectionMock{
		readBuf:   &bytes.Buffer{},
		writeBuf:  &bytes.Buffer{},
		responses: responses,
	}
}

// EnableCycling enables automatic response cycling for benchmarks.
// When enabled, the mock will automatically reset responses when exhausted.
func (m *ConnectionMock) EnableCycling() {
	m.cycling = true
}

// Read returns bytes of the current reply, moving to the next one when the
// current one is used up. With cycling, the replies start over after the last.
func (m *ConnectionMock) Read(b []byte) (n int, err error) {
	if m.readBuf.Len() == 0 {
		if m.cycling && m.next == len(m.responses) {
			m.next = 0
		}
		if m.next < len(m.responses) {
			m.readBuf.Reset()
			m.readBuf.WriteString(m.responses[m.next])
			m.next++
		}
	}
	return m.readBuf.Read(b)
}

func (m *ConnectionMock) Write(b []byte) (n int, err error) {
	return m.writeBuf.Write(b)
}

func (m *ConnectionMock) Close() error {
	return nil
}

func (m *ConnectionMock) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0}
}

func (m *ConnectionMock) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 11211}
}

func (m *ConnectionMock) SetDeadline(t time.Time) error      { return nil }
func (m *ConnectionMock) SetReadDeadline(t time.Time) error  { return nil }
func (m *ConnectionMock) SetWriteDeadline(t time.Time) error { return nil }

// GetWrittenRequest returns the raw request bytes written to the mock connection
func (m *ConnectionMock) GetWrittenRequest() string {
	return m.writeBuf.String()
}
