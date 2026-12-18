package main

import (
	"encoding/base64"
	"fmt"
)

// The text protocol on the same connection as meta commands.
// The flush cases run last: they empty the server.
func init() {
	add("text/set-then-mg", func(s *session) {
		s.expRaw("set "+s.k+" 42 0 5\r\nhello\r\n", "STORED")
		s.exp("mg "+s.k+" v f t", "VA 5 f42 t-1\r\nhello")
	})

	add("text/ms-then-get", func(s *session) {
		s.set(s.k, "world", "F7")
		s.exp("get "+s.k, "VALUE "+s.k+" 7 5\r\nworld\r\nEND")
		cas := token(s.exp("mg "+s.k+" c", "HD c{n}"), 'c')
		s.notef("gets shows the same CAS as mg c")
		s.exp("gets "+s.k, fmt.Sprintf("VALUE %s 7 5 %s\r\nworld\r\nEND", s.k, cas))
	})

	add("text/cas-with-meta-cas", func(s *session) {
		s.set(s.k, "x")
		cas := token(s.exp("mg "+s.k+" c", "HD c{n}"), 'c')
		s.expRaw(fmt.Sprintf("cas %s 0 0 1 %s\r\ny\r\n", s.k, cas), "STORED")
		s.expRaw(fmt.Sprintf("cas %s 0 0 1 %s\r\nz\r\n", s.k, cas), "EXISTS")
	})

	add("text/incr-decr-touch-delete", func(s *session) {
		s.set(s.k, "10")
		s.exp("incr "+s.k+" 5", "15")
		s.exp("decr "+s.k+" 20", "0")
		s.exp("touch "+s.k+" 60", "TOUCHED")
		s.exp("mg "+s.k+" t", "HD t{~60}")
		s.exp("gat 30 "+s.k, "VALUE "+s.k+" 0 2\r\n0 \r\nEND")
		s.exp("delete "+s.k, "DELETED")
		s.exp("delete "+s.k, "NOT_FOUND")
	})

	add("text/get-binary-key", func(s *session) {
		enc := base64.StdEncoding.EncodeToString([]byte(s.k))
		s.expRaw(msReq(enc, "x", "b"), "HD")
		s.notef("the text protocol sees the decoded key")
		s.exp("get "+s.k, "VALUE "+s.k+" 0 1\r\nx\r\nEND")
	})

	add("text/get-stale-item", func(s *session) {
		s.set(s.k, "x")
		s.exp("md "+s.k+" I", "HD")
		s.notef("get returns a stale item with no sign that it is stale")
		s.exp("get "+s.k, "VALUE "+s.k+" 0 1\r\nx\r\nEND")
		s.notef("and does not consume the win token")
		s.exp("mg "+s.k, "HD X W")
	})

	add("text/get-vivified-stub", func(s *session) {
		s.exp("mg "+s.k+" N30", "HD W")
		s.exp("get "+s.k, "VALUE "+s.k+" 0 0\r\n\r\nEND")
	})

	add("text/version-and-verbosity", func(s *session) {
		s.exp("version", "VERSION {*}")
		s.exp("verbosity 0", "OK")
	})

	add("text/quit", func(s *session) {
		s.send("quit\r\n")
		s.expClosed()
	})

	add("text/flush-all", func(s *session) {
		s.set(s.k, "x")
		s.exp("flush_all", "OK")
		s.exp("mg "+s.k+" v", "EN")
		s.notef("noreply suppresses OK")
		s.send("flush_all noreply\r\nmn\r\n")
		s.expRead("MN")
	})

	add("text/flush-all-delayed", func(s *session) {
		s.set(s.k, "x")
		s.exp("flush_all 2", "OK")
		s.exp("mg "+s.k+" v", "VA 1\r\nx")
		s.sleep(3e9)
		s.exp("mg "+s.k+" v", "EN")
	})
}
