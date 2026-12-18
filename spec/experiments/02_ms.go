package main

import (
	"fmt"
	"strings"
	"time"
)

// Meta Set (ms).
func init() {
	add("ms/set", func(s *session) {
		s.expRaw("ms "+s.k+" 5\r\nhello\r\n", "HD")
		s.expRaw("ms "+s.k+" 5 MS\r\nworld\r\n", "HD")
		s.exp("mg "+s.k+" v", "VA 5\r\nworld")
	})

	add("ms/zero-length-value", func(s *session) {
		s.expRaw("ms "+s.k+" 0\r\n\r\n", "HD")
		s.exp("mg "+s.k+" v s", "VA 0 s0\r\n")
	})

	add("ms/binary-value", func(s *session) {
		value := "a\r\nb\x00c\nd\r"
		s.expRaw(msReq(s.k, value), "HD")
		s.exp("mg "+s.k+" v", fmt.Sprintf("VA %d\r\n%s", len(value), value))
	})

	add("ms/return-flags", func(s *session) {
		s.expRaw("ms "+s.k+" 5 c k s O9\r\nhello\r\n", "HD c{n} k"+s.k+" s5 O9")
		s.expRaw("ms "+s.k+" 5 O9 s k c\r\nhello\r\n", "HD O9 s5 k"+s.k+" c{n}")
	})

	add("ms/return-flags-not-for-ms", func(s *session) {
		s.notef("t, f, v, h, l are accepted but return nothing on ms")
		s.expRaw("ms "+s.k+" 5 t f v h l\r\nhello\r\n", "HD")
	})

	add("ms/client-flags-F", func(s *session) {
		s.set(s.k, "x", "F123")
		s.exp("mg "+s.k+" f", "HD f123")
		s.notef("omitted F resets the flags to 0")
		s.set(s.k, "x")
		s.exp("mg "+s.k+" f", "HD f0")
		s.set(s.k, "x", "F4294967295")
		s.exp("mg "+s.k+" f", "HD f4294967295")
	})

	add("ms/client-flags-F-invalid", func(s *session) {
		s.notef("the payload is swallowed after a flag error: the connection stays usable")
		s.expRaw(msReq(s.k, "x", "F4294967296"), "CLIENT_ERROR bad command line format")
		s.expRaw(msReq(s.k, "x", "F-1"), "CLIENT_ERROR bad command line format")
		s.expRaw(msReq(s.k, "x", "Fabc"), "CLIENT_ERROR bad command line format")
		s.expOpen()
		s.exp("mg "+s.k, "EN")
	})

	add("ms/ttl-T", func(s *session) {
		s.set(s.k, "x", "T60")
		s.exp("mg "+s.k+" t", "HD t{~60}")
		s.set(s.k, "x", "T0")
		s.exp("mg "+s.k+" t", "HD t-1")
		s.notef("an ms without T replaces the TTL with unlimited")
		s.set(s.k, "x", "T60")
		s.set(s.k, "y")
		s.exp("mg "+s.k+" t", "HD t-1")
	})

	add("ms/ttl-T-expiry", func(s *session) {
		s.set(s.k, "x", "T1")
		s.sleep(2500 * time.Millisecond)
		s.exp("mg "+s.k+" v", "EN")
	})

	add("ms/ttl-T-negative-expires-immediately", func(s *session) {
		s.set(s.k, "x", "T-1")
		s.exp("mg "+s.k+" v", "EN")
	})

	add("ms/ttl-T-over-30-days-is-absolute", func(s *session) {
		s.notef("2592001 is past 30 days, so a unix time in 1970: already expired")
		s.set(s.k, "x", "T2592001")
		s.exp("mg "+s.k+" v", "EN")
		future := time.Now().Add(time.Hour).Unix()
		s.set(s.k, "x", fmt.Sprintf("T%d", future))
		s.exp("mg "+s.k+" t", "HD t{n}")
	})

	add("ms/add-ME", func(s *session) {
		s.expRaw(msReq(s.k, "first", "ME"), "HD")
		s.expRaw(msReq(s.k, "again", "ME"), "NS")
		s.exp("mg "+s.k+" v", "VA 5\r\nfirst")
	})

	add("ms/replace-MR", func(s *session) {
		s.expRaw(msReq(s.k, "x", "MR"), "NS")
		s.exp("mg "+s.k, "EN")
		s.set(s.k, "x")
		s.expRaw(msReq(s.k, "y", "MR"), "HD")
		s.exp("mg "+s.k+" v", "VA 1\r\ny")
	})

	add("ms/append-MA-prepend-MP", func(s *session) {
		s.set(s.k, "mid", "F7", "T100")
		s.expRaw(msReq(s.k, ">>", "MA", "s"), "HD s5")
		s.expRaw(msReq(s.k, "<<", "MP", "s"), "HD s7")
		s.notef("append/prepend keep the client flags and TTL of the item, and ignore F and T")
		s.expRaw(msReq(s.k, "!", "MA", "F9", "T5"), "HD")
		s.exp("mg "+s.k+" v f t", "VA 8 f7 t{~100}\r\n<<mid>>!")
	})

	add("ms/append-prepend-on-miss", func(s *session) {
		s.expRaw(msReq(s.k, "x", "MA"), "NS")
		s.expRaw(msReq(s.k, "x", "MP"), "NS")
		s.exp("mg "+s.k, "EN")
	})

	add("ms/append-prepend-vivify-N", func(s *session) {
		s.expRaw(msReq(s.k, "abc", "MA", "N60"), "HD")
		s.exp("mg "+s.k+" v t", "VA 3 t{~60}\r\nabc")
		s.expRaw(msReq(s.k+"-p", "abc", "MP", "N60"), "HD")
		s.exp("mg "+s.k+"-p v t", "VA 3 t{~60}\r\nabc")
		s.notef("N on a hit is ignored: the TTL is kept")
		s.expRaw(msReq(s.k, "def", "MA", "N5"), "HD")
		s.exp("mg "+s.k+" v t", "VA 6 t{~60}\r\nabcdef")
	})

	add("ms/mode-tokens", func(s *session) {
		s.notef("lowercase modes are invalid")
		s.expRaw(msReq(s.k, "x", "Ms"), "CLIENT_ERROR invalid mode for ms M token")
		s.expRaw(msReq(s.k, "x", "MX"), "CLIENT_ERROR invalid mode for ms M token")
		s.expRaw(msReq(s.k, "x", "M"), "CLIENT_ERROR invalid mode for ms M token")
		s.notef("only the first character of the mode token is read")
		s.expRaw(msReq(s.k, "x", "MSet"), "HD")
		s.notef("the payload was swallowed after each error")
		s.expOpen()
	})

	add("ms/cas-C", func(s *session) {
		s.set(s.k, "x")
		cas := token(s.exp("mg "+s.k+" c", "HD c{n}"), 'c')
		s.expRaw(msReq(s.k, "y", "C"+cas, "c"), "HD c{n}")
		s.notef("the old CAS no longer matches")
		s.expRaw(msReq(s.k, "z", "C"+cas), "EX")
		s.exp("mg "+s.k+" v", "VA 1\r\ny")
	})

	add("ms/cas-C-on-miss", func(s *session) {
		s.expRaw(msReq(s.k, "x", "C12345"), "NF")
	})

	add("ms/cas-C0", func(s *session) {
		s.set(s.k, "x")
		s.notef("C0 is a compare against 0, which no stored item has")
		s.expRaw(msReq(s.k, "y", "C0"), "EX")
		s.expRaw(msReq(s.k+"-missing", "y", "C0"), "NF")
	})

	add("ms/cas-C-with-modes", func(s *session) {
		s.set(s.k, "x")
		cas := token(s.exp("mg "+s.k+" c", "HD c{n}"), 'c')
		s.notef("append honours C")
		s.expRaw(msReq(s.k, "y", "MA", "C1"), "EX")
		s.expRaw(msReq(s.k, "y", "MA", "C"+cas), "HD")
		cas = token(s.exp("mg "+s.k+" c", "HD c{n}"), 'c')
		s.notef("replace with C behaves as cas")
		s.expRaw(msReq(s.k, "z", "MR", "C1"), "EX")
		s.expRaw(msReq(s.k, "z", "MR", "C"+cas), "HD")
		s.notef("add with C on an existing item is NS whatever the CAS")
		s.expRaw(msReq(s.k, "w", "ME", "C1"), "NS")
		s.notef("on a missing item: replace is NF, append is NS, add stores")
		s.expRaw(msReq(s.k+"-r", "w", "MR", "C1"), "NF")
		s.expRaw(msReq(s.k+"-a", "w", "MA", "C1"), "NS")
		s.expRaw(msReq(s.k+"-e", "w", "ME", "C1"), "HD")
	})

	add("ms/explicit-cas-E", func(s *session) {
		s.expRaw(msReq(s.k, "x", "E12345", "c"), "HD c12345")
		s.exp("mg "+s.k+" c", "HD c12345")
		s.notef("E combined with C: compare against the old, store the new")
		s.expRaw(msReq(s.k, "y", "C12345", "E99999", "c"), "HD c99999")
		s.notef("E0 means no override: the server assigns the next CAS")
		got := s.expRaw(msReq(s.k, "z", "E0", "c"), "HD c{n}")
		if token(got, 'c') == "0" {
			s.failures++
		}
	})

	add("ms/invalidate-I", func(s *session) {
		s.expRaw(msReq(s.k, "v2", "E200"), "HD")
		s.notef("I with a CAS lower than the item's: stored, but marked stale")
		s.expRaw(msReq(s.k, "v1", "C100", "I", "E150"), "HD")
		s.exp("mg "+s.k+" v c", "VA 2 c150 X W\r\nv1")
		s.notef("I with a mismatching higher CAS is still EX")
		s.expRaw(msReq(s.k, "v3", "C999", "I"), "EX")
		s.notef("I without C has no effect")
		s.expRaw(msReq(s.k+"-noc", "v", "I"), "HD")
		s.exp("mg "+s.k+"-noc v", "VA 1\r\nv")
	})

	add("ms/quiet-q", func(s *session) {
		s.notef("q hides HD only")
		s.send(msReq(s.k, "x", "q") + msReq(s.k, "x", "q", "ME") + msReq(s.k+"-miss", "x", "q", "MR") + msReq(s.k, "x", "q", "C1") + "mn\r\n")
		s.expRead("NS")
		s.expRead("NS")
		s.expRead("EX")
		s.expRead("MN")
	})

	add("ms/datalen-invalid-closes", func(s *session) {
		s.notef("an unparsable length closes the connection, as the payload cannot be skipped")
		s.exp("ms "+s.k+" abc", "CLIENT_ERROR bad command line format")
		s.expClosed()
		s.reconnect()
		s.exp("ms "+s.k+" -1", "CLIENT_ERROR bad command line format")
		s.expClosed()
	})

	add("ms/datalen-missing", func(s *session) {
		s.notef("without a length there is no payload to skip: the connection stays open")
		s.exp("ms "+s.k, "CLIENT_ERROR bad command line format")
		s.expOpen()
	})

	add("ms/data-longer-than-datalen", func(s *session) {
		s.notef("the server reads datalen+2 bytes and expects them to end in CRLF")
		s.expRaw("ms "+s.k+" 3\r\nhello\r\n", "CLIENT_ERROR bad data chunk")
		s.notef("the bytes after the chunk are parsed as commands: here the trailing CRLF, an empty line")
		s.expRead("CLIENT_ERROR bad command line format")
		s.expOpen()
		s.exp("mg "+s.k, "EN")
	})

	add("ms/data-shorter-than-datalen", func(s *session) {
		s.notef("the server waits for the missing bytes, and takes the next command as data")
		s.send("ms " + s.k + " 12\r\nhello\r\n")
		s.expRead(respTimeout)
		s.send("mg ab\r\n")
		s.expRead("HD")
		s.exp("mg "+s.k+" v", "VA 12\r\nhello\r\nmg ab")
	})

	add("ms/data-without-crlf", func(s *session) {
		s.expRaw("ms "+s.k+" 5\r\nhelloXY", "CLIENT_ERROR bad data chunk")
		s.expOpen()
		s.expRaw("ms "+s.k+" 5\r\nhello\n", respTimeout)
	})

	add("ms/too-large", func(s *session) {
		big := strings.Repeat("x", 2*1024*1024)
		s.notef("over the 1MB item size: the payload is swallowed and the connection stays usable")
		s.expRaw(msReq(s.k, big), "SERVER_ERROR object too large for cache")
		s.expOpen()
		s.exp("mg "+s.k, "EN")
	})

	add("ms/too-large-removes-old-value", func(s *session) {
		s.set(s.k, "old")
		big := strings.Repeat("x", 2*1024*1024)
		s.expRaw(msReq(s.k, big), "SERVER_ERROR object too large for cache")
		s.notef("a failed set deletes the existing item, so that it cannot go stale")
		s.exp("mg "+s.k+" v", "EN")
	})

	add("ms/largest-value", func(s *session) {
		s.notef("the 1MB limit includes the item header and key")
		s.expRaw(msReq(s.k, strings.Repeat("x", 1024*1024)), "SERVER_ERROR object too large for cache")
		s.expRaw(msReq(s.k, strings.Repeat("x", 1024*1024-512)), "HD")
		s.exp("mg "+s.k+" s", "HD s1048064")
	})
}
