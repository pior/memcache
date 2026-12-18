package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A case runs on its own connection with its own keys, so a protocol error or
// a closed connection in one case cannot leak into the next.
type testCase struct {
	id string
	fn func(s *session)
}

var cases []testCase

func add(id string, fn func(s *session)) {
	cases = append(cases, testCase{id: id, fn: fn})
}

const readTimeout = 500 * time.Millisecond

// Sentinels recorded as the "response" when the server sends nothing or
// closes the connection, so that they can be expected like any response.
const (
	respTimeout = "<no response>"
	respClosed  = "<connection closed>"
)

type session struct {
	id       string
	addr     string
	conn     net.Conn
	r        *bufio.Reader
	log      strings.Builder
	failures int
	// k is a key unique to the case; use k+"-suffix" for more.
	k string
}

func newSession(addr, id string) *session {
	s := &session{id: id, addr: addr, k: strings.NewReplacer("/", "-").Replace(id)}
	s.dial()
	return s
}

func (s *session) dial() {
	conn, err := net.Dial("tcp", s.addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dial %s: %v\n", s.addr, err)
		os.Exit(2)
	}
	s.conn = conn
	s.r = bufio.NewReaderSize(conn, 64*1024)
}

func (s *session) close() { s.conn.Close() }

// reconnect drops the connection and opens a new one, for cases that need
// to keep going after the server closed the first.
func (s *session) reconnect() {
	s.conn.Close()
	s.dial()
	s.notef("(reconnected)")
}

func (s *session) notef(format string, args ...any) {
	fmt.Fprintf(&s.log, "# "+format+"\n", args...)
}

// send writes raw bytes without reading anything back.
func (s *session) send(raw string) {
	s.logLines(">", raw)
	if _, err := io.WriteString(s.conn, raw); err != nil {
		s.notef("write error: %v", err)
	}
}

// read reads exactly one response: a status line, plus the data block for VA,
// or every line up to END for the text protocol's multi-line responses.
func (s *session) read() string {
	resp := s.readResponse()
	s.logLines("<", resp)
	return resp
}

func (s *session) readResponse() string {
	line, err := s.readLine()
	if err != nil {
		return err.Error()
	}
	switch {
	case strings.HasPrefix(line, "VA "):
		size, perr := strconv.Atoi(strings.Fields(line)[1])
		if perr != nil {
			return line
		}
		return line + s.readBlock(size+2)
	case strings.HasPrefix(line, "VALUE "), strings.HasPrefix(line, "STAT "), strings.HasPrefix(line, "ITEM "):
		var b strings.Builder
		for {
			b.WriteString(line)
			if strings.HasPrefix(line, "VALUE ") {
				fields := strings.Fields(line)
				size, _ := strconv.Atoi(fields[3])
				b.WriteString(s.readBlock(size + 2))
			}
			line, err = s.readLine()
			if err != nil {
				b.WriteString(err.Error())
				return b.String()
			}
			if line == "END\r\n" {
				b.WriteString(line)
				return b.String()
			}
		}
	}
	return line
}

func (s *session) readLine() (string, error) {
	s.conn.SetReadDeadline(time.Now().Add(readTimeout))
	line, err := s.r.ReadString('\n')
	if err != nil {
		if line != "" {
			return line, nil
		}
		var nerr net.Error
		if errors.As(err, &nerr) && nerr.Timeout() {
			return "", errors.New(respTimeout)
		}
		return "", errors.New(respClosed)
	}
	return line, nil
}

func (s *session) readBlock(n int) string {
	s.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, n)
	got, err := io.ReadFull(s.r, buf)
	if err != nil {
		return string(buf[:got]) + "<short data block: " + err.Error() + ">"
	}
	return string(buf)
}

// exp sends a request line (CRLF appended) and checks the one response it
// gets against want (CRLF appended), a pattern: {n} matches an integer, {*}
// any token, {~30} matches 30 or 29 (a TTL read across a clock tick),
// everything else is literal.
func (s *session) exp(req, want string) string {
	return s.expRaw(req+"\r\n", want)
}

// expRaw sends raw bytes and checks the single response against want.
func (s *session) expRaw(raw, want string) string {
	s.send(raw)
	return s.expRead(want)
}

// expRead reads one response and checks it against want.
func (s *session) expRead(want string) string {
	got := s.read()
	s.check(got, want)
	return got
}

func (s *session) check(got, want string) {
	if !strings.HasPrefix(want, "<") {
		want += "\r\n"
	}
	if !matchPattern(want, got) {
		s.failures++
		s.logLines("!! want", want)
	}
}

// set stores value under key with ms and expects HD.
func (s *session) set(key, value string, flags ...string) {
	s.expRaw(msReq(key, value, flags...), "HD")
}

// expOpen checks the connection still serves requests.
func (s *session) expOpen() { s.exp("mn", "MN") }

// expClosed checks the server closed the connection.
func (s *session) expClosed() { s.expRead(respClosed) }

func msReq(key, value string, flags ...string) string {
	line := fmt.Sprintf("ms %s %d", key, len(value))
	if len(flags) > 0 {
		line += " " + strings.Join(flags, " ")
	}
	return line + "\r\n" + value + "\r\n"
}

func (s *session) sleep(d time.Duration) {
	s.notef("sleep %s", d)
	time.Sleep(d)
}

// token returns the value of a response flag, e.g. token("HD c42 t-1", 'c') is "42".
func token(resp string, flag byte) string {
	line, _, _ := strings.Cut(resp, "\r\n")
	for _, f := range strings.Fields(line)[1:] {
		if f[0] == flag {
			return f[1:]
		}
	}
	return ""
}

var placeholder = regexp.MustCompile(`\{n\}|\{\*\}|\{~[0-9]+\}`)

func matchPattern(pattern, got string) bool {
	var re strings.Builder
	re.WriteString(`(?s)\A`)
	last := 0
	for _, loc := range placeholder.FindAllStringIndex(pattern, -1) {
		re.WriteString(regexp.QuoteMeta(pattern[last:loc[0]]))
		switch ph := pattern[loc[0]:loc[1]]; ph {
		case "{n}":
			re.WriteString(`-?[0-9]+`)
		case "{*}":
			re.WriteString(`[^ \r\n]+`)
		default:
			n, _ := strconv.Atoi(ph[2 : len(ph)-1])
			fmt.Fprintf(&re, "(?:%d|%d)", n, n-1)
		}
		last = loc[1]
	}
	re.WriteString(regexp.QuoteMeta(pattern[last:]))
	re.WriteString(`\z`)
	return regexp.MustCompile(re.String()).MatchString(got)
}

// logLines writes data with CR and LF made visible, one wire line per log line,
// eliding long payloads.
func (s *session) logLines(prefix, data string) {
	if len(data) > 300 {
		data = data[:80] + fmt.Sprintf("...<%d bytes total>...", len(data)) + data[len(data)-20:]
	}
	for len(data) > 0 {
		line, rest, found := strings.Cut(data, "\n")
		if found {
			line += "\n"
		}
		fmt.Fprintf(&s.log, "%s %s\n", prefix, visible(line))
		data = rest
	}
}

func visible(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		switch {
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\\':
			b.WriteString(`\\`)
		case c < 0x20 || c >= 0x7f:
			fmt.Fprintf(&b, `\x%02x`, c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}
