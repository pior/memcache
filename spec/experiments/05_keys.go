package main

import (
	"encoding/base64"
	"fmt"
	"strings"
)

// Keys, base64 keys, opaque tokens, and the me and mn commands.
func init() {
	add("keys/max-length", func(s *session) {
		key := strings.Repeat("a", 250)
		s.set(key, "x")
		s.exp("mg "+key+" v", "VA 1\r\nx")
	})

	add("keys/too-long", func(s *session) {
		key := strings.Repeat("b", 251)
		s.exp("mg "+key+" v", "CLIENT_ERROR bad command line format")
		s.exp("md "+key, "CLIENT_ERROR bad command line format")
		s.exp("ma "+key, "CLIENT_ERROR invalid or duplicate flag")
		s.notef("ms swallows the payload")
		s.expRaw(msReq(key, "x"), "CLIENT_ERROR bad command line format")
		s.notef("the connection stays usable")
		s.expOpen()
	})

	add("keys/missing", func(s *session) {
		s.exp("mg", "CLIENT_ERROR bad command line format")
		s.expOpen()
		s.exp("md", "CLIENT_ERROR bad command line format")
		s.expOpen()
		s.exp("ma", "CLIENT_ERROR bad command line format")
		s.expOpen()
	})

	add("keys/separator-is-space-runs", func(s *session) {
		s.set(s.k, "x")
		s.notef("runs of spaces separate tokens; there is no empty key")
		s.exp("mg  "+s.k+"   v  ", "VA 1\r\nx")
	})

	add("keys/control-characters-accepted", func(s *session) {
		s.notef("the server does not reject control characters in keys (the protocol forbids them)")
		for _, c := range []string{"\x01", "\t", "\v", "\f", "\x7f", "\x00"} {
			key := s.k + c + "x"
			s.set(key, "x")
			s.exp("mg "+key+" v", "VA 1\r\nx")
		}
	})

	add("keys/non-ascii-accepted", func(s *session) {
		key := s.k + "-é漢"
		s.set(key, "x")
		s.exp("mg "+key+" v k", "VA 1 k"+key+"\r\nx")
	})

	add("keys/bare-cr-is-part-of-key", func(s *session) {
		s.notef("only LF ends a line; a CR before it is stripped, any other CR is data")
		s.set(s.k+"\rx", "x")
		s.exp("mg "+s.k+"\rx v", "VA 1\r\nx")
	})

	add("base64/round-trip", func(s *session) {
		enc := base64.StdEncoding.EncodeToString([]byte("bin\x00\xffkey"))
		s.expRaw(msReq(enc, "x", "b"), "HD")
		s.notef("k returns the key encoded, followed by a b flag")
		s.exp("mg "+enc+" b k v", "VA 1 k"+enc+" b\r\nx")
		s.exp("md "+enc+" b k", "HD k"+enc+" b")
	})

	add("base64/shares-the-ascii-namespace", func(s *session) {
		enc := base64.StdEncoding.EncodeToString([]byte(s.k))
		s.expRaw(msReq(enc, "x", "b"), "HD")
		s.notef("the decoded key is the item key: an ascii request finds it")
		s.exp("mg "+s.k+" v", "VA 1\r\nx")
		s.notef("the item remembers it was stored binary: k answers in base64 even to an ascii request")
		s.exp("mg "+s.k+" k", "HD k"+enc+" b")
	})

	add("base64/decoded-key-may-contain-spaces", func(s *session) {
		enc := base64.StdEncoding.EncodeToString([]byte("with space\r\n"))
		s.expRaw(msReq(enc, "x", "b"), "HD")
		s.exp("mg "+enc+" b v", "VA 1\r\nx")
	})

	add("base64/invalid", func(s *session) {
		s.exp("mg !!!! b", "CLIENT_ERROR error decoding key")
		s.notef("unpadded")
		s.exp("mg aGVsbG8 b", "CLIENT_ERROR error decoding key")
		s.expOpen()
	})

	add("base64/length-limit-is-on-encoded-key", func(s *session) {
		raw186 := strings.Repeat("\xab", 186)
		enc := base64.StdEncoding.EncodeToString([]byte(raw186))
		s.notef("186 bytes encode to %d", len(enc))
		s.expRaw(msReq(enc, "x", "b"), "HD")
		enc189 := base64.StdEncoding.EncodeToString([]byte(raw186 + "abc"))
		s.notef("189 bytes encode to %d, over 250", len(enc189))
		s.exp("mg "+enc189+" b", "CLIENT_ERROR bad command line format")
	})

	add("opaque/max-length", func(s *session) {
		s.set(s.k, "1")
		s.notef("the 32-byte limit counts the O: the opaque itself is at most 31 bytes")
		op := strings.Repeat("o", 31)
		s.exp("mg "+s.k+" O"+op, "HD O"+op)
		s.exp("mg "+s.k+" O"+op+" v", "VA 1 O"+op+"\r\n1")
		s.exp("mg "+s.k+" O"+op+"x", "CLIENT_ERROR opaque token too long")
		s.exp("mg "+s.k+" O"+op+"x v", "CLIENT_ERROR opaque token too long")
		s.notef("on a miss too")
		s.exp("mg "+s.k+"-miss O"+op+"x", "CLIENT_ERROR opaque token too long")
		s.expRaw(msReq(s.k, "2", "O"+op+"x"), "CLIENT_ERROR opaque token too long")
		s.exp("md "+s.k+" O"+op+"x", "CLIENT_ERROR opaque token too long")
		s.exp("ma "+s.k+" O"+op+"x", "CLIENT_ERROR opaque token too long")
		s.expOpen()
		s.notef("the rejected ms did not store, the rejected md did not delete")
		s.exp("mg "+s.k+" v", "VA 1\r\n{n}")
	})

	add("me/hit", func(s *session) {
		s.set(s.k, "hello", "T100")
		s.exp("me "+s.k, "ME "+s.k+" exp={~100} la=0 cas={n} fetch=no cls=1 size={n}")
		s.notef("me is not a fetch")
		s.exp("mg "+s.k+" h", "HD h0")
		s.exp("me "+s.k, "ME "+s.k+" exp={~100} la=0 cas={n} fetch=yes cls=1 size={n}")
	})

	add("me/unlimited", func(s *session) {
		s.set(s.k, "x")
		s.exp("me "+s.k, "ME "+s.k+" exp=-1 la=0 cas={n} fetch=no cls=1 size={n}")
	})

	add("me/miss", func(s *session) {
		s.exp("me "+s.k, "EN")
	})

	add("me/base64", func(s *session) {
		enc := base64.StdEncoding.EncodeToString([]byte("bin\x00key"))
		s.expRaw(msReq(enc, "x", "b"), "HD")
		s.notef("since 1.6.40: me only decodes the key if b is followed by another token")
		s.exp("me "+enc+" b", "EN")
		s.exp("me "+enc+" b x", fmt.Sprintf("ME %s exp=-1 la=0 cas={n} fetch=no cls=1 size={n}", enc))
	})

	add("mn/noop", func(s *session) {
		s.exp("mn", "MN")
		s.notef("extra tokens are ignored")
		s.exp("mn foo v O1", "MN")
	})
}
