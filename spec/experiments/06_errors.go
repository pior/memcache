package main

import "strings"

// Protocol errors, and whether the connection survives them.
func init() {
	add("errors/unknown-command", func(s *session) {
		s.exp("xx key", "ERROR")
		s.exp("MG key v", "ERROR")
		s.exp("mz key", "ERROR")
		s.expOpen()
	})

	add("errors/empty-line", func(s *session) {
		s.exp("", "CLIENT_ERROR bad command line format")
		s.exp("   ", "ERROR")
		s.expOpen()
	})

	add("errors/bare-lf-line-ending", func(s *session) {
		s.set(s.k, "x")
		s.expRaw("mg "+s.k+" v\n", "VA 1\r\nx")
		s.expRaw("mg "+s.k+"\n", "HD")
		s.expRaw("md "+s.k+"-miss\n", "NF")
		s.expRaw("version\n", "VERSION {*}")
		s.notef("since 1.6.40: mn with a bare LF is rejected")
		s.expRaw("mn\n", "CLIENT_ERROR bad command line format")
		s.expRaw("ms "+s.k+" 1\nx\r\n", "HD")
		s.notef("the data block must end with CRLF: the server waits for a third byte")
		s.expRaw("ms "+s.k+" 1\nx\n", respTimeout)
		s.send("\n")
		s.expRead("CLIENT_ERROR bad data chunk")
		s.expOpen()
	})

	add("errors/duplicate-flag", func(s *session) {
		s.set(s.k, "x")
		s.exp("mg "+s.k+" v v", "CLIENT_ERROR duplicate flag")
		s.exp("mg "+s.k+" O1 O2", "CLIENT_ERROR duplicate flag")
		s.notef("only the first character of a token counts: T30 and T60 are both T")
		s.exp("mg "+s.k+" T30 T60", "CLIENT_ERROR duplicate flag")
		s.exp("md "+s.k+" q q", "CLIENT_ERROR duplicate flag")
		s.expRaw(msReq(s.k, "y", "T1", "T2"), "CLIENT_ERROR duplicate flag")
		s.expOpen()
		s.exp("mg "+s.k+" v", "VA 1\r\nx")
	})

	add("errors/invalid-flag", func(s *session) {
		s.set(s.k, "x")
		s.notef("an unknown letter")
		s.exp("mg "+s.k+" S5", "CLIENT_ERROR invalid flag")
		s.exp("mg "+s.k+" a", "CLIENT_ERROR invalid flag")
		s.exp("mg "+s.k+" 1", "CLIENT_ERROR invalid flag")
		s.notef("a flag that is not a letter or digit fails earlier, in the request parser")
		s.exp("mg "+s.k+" @", "CLIENT_ERROR bad command line format")
		s.exp("mg "+s.k+" \x7f", "CLIENT_ERROR bad command line format")
		s.exp("mg "+s.k+" \xc3", "CLIENT_ERROR bad command line format")
		s.expOpen()
	})

	add("errors/flag-without-token-ignores-suffix", func(s *session) {
		s.set(s.k, "x")
		s.notef("flags that take no token ignore what follows the flag character")
		s.exp("mg "+s.k+" value kkk", "VA 1 k"+s.k+"\r\nx")
	})

	add("errors/bad-numeric-token", func(s *session) {
		s.set(s.k, "x")
		for _, f := range []string{"T", "Tabc", "T1x", "N", "R", "C", "Cabc", "E", "E-1"} {
			s.exp("mg "+s.k+" "+f, "CLIENT_ERROR bad token in command line format")
		}
		s.expOpen()
	})

	add("errors/too-many-tokens", func(s *session) {
		s.set(s.k, "x")
		flags18 := "v k c f s t h l u q O1 P L T60 E1 R1 C1 x"
		s.notef("command + key + 18 flags = 20 tokens: accepted (t comes before T60, so it shows the old TTL)")
		s.exp("mg "+s.k+" "+flags18, "VA 1 k"+s.k+" c{n} f0 s1 t-1 h0 l0 O1\r\nx")
		s.notef("21 tokens: rejected")
		s.exp("mg "+s.k+" "+flags18+" I", "CLIENT_ERROR options flags are too long")
		s.expOpen()
	})

	add("errors/line-too-long-closes", func(s *session) {
		s.notef("more than 2048 bytes without a newline: the server closes the connection")
		s.send("mg " + strings.Repeat("a", 3000))
		s.expClosed()
	})

	add("errors/long-line-with-newline", func(s *session) {
		s.notef("a long line is fine if it ends before the read buffer fills; the key is checked")
		s.exp("mg "+strings.Repeat("a", 3000)+" v", "CLIENT_ERROR bad command line format")
		s.expOpen()
	})

	add("errors/http-request-closes", func(s *session) {
		s.send("GET / HTTP/1.1\r\n")
		s.expClosed()
	})

	add("errors/error-mid-pipeline", func(s *session) {
		s.set(s.k, "x")
		s.notef("errors take their place in the response stream, the next commands run")
		s.send("mg " + s.k + " v O1\r\nxx\r\nmg " + s.k + " v v O3\r\nmg " + s.k + "-miss v O4\r\nmg " + s.k + " v O5\r\n")
		s.expRead("VA 1 O1\r\nx")
		s.expRead("ERROR")
		s.expRead("CLIENT_ERROR duplicate flag")
		s.expRead("EN O4")
		s.expRead("VA 1 O5\r\nx")
	})

	add("errors/quiet-does-not-hide-errors", func(s *session) {
		s.send("mg " + s.k + " q v v\r\nmd " + s.k + " q @\r\nmn\r\n")
		s.expRead("CLIENT_ERROR duplicate flag")
		s.expRead("CLIENT_ERROR bad command line format")
		s.expRead("MN")
	})
}
