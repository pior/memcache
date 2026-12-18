package main

import "fmt"

// Meta Delete (md).
func init() {
	add("md/delete", func(s *session) {
		s.set(s.k, "x")
		s.exp("md "+s.k, "HD")
		s.exp("mg "+s.k, "EN")
		s.exp("md "+s.k, "NF")
	})

	add("md/return-flags", func(s *session) {
		s.set(s.k, "x")
		s.exp("md "+s.k+" k O5", "HD k"+s.k+" O5")
		s.notef("NF reflects them too")
		s.exp("md "+s.k+" O5 k", "NF O5 k"+s.k)
		s.notef("c, s, t, f, v are accepted and return nothing")
		s.set(s.k, "x")
		s.exp("md "+s.k+" c s t f v", "HD")
	})

	add("md/quiet-q", func(s *session) {
		s.set(s.k, "x")
		s.notef("q hides HD, not NF or EX")
		s.set(s.k+"-cas", "x")
		s.send("md " + s.k + " q\r\nmd " + s.k + " q\r\nmd " + s.k + "-cas q C1\r\nmn\r\n")
		s.expRead("NF")
		s.expRead("EX")
		s.expRead("MN")
	})

	add("md/cas-C", func(s *session) {
		s.set(s.k, "x")
		cas := token(s.exp("mg "+s.k+" c", "HD c{n}"), 'c')
		s.exp("md "+s.k+" C1", "EX")
		s.exp("md "+s.k+" C"+cas, "HD")
		s.exp("md "+s.k+" C"+cas, "NF")
	})

	add("md/invalidate-I", func(s *session) {
		s.set(s.k, "hello", "F5", "T100")
		before := token(s.exp("mg "+s.k+" c", "HD c{n}"), 'c')
		s.exp("md "+s.k+" I", "HD")
		s.notef("the item keeps its value, flags and TTL, gets a new CAS, and is stale")
		got := s.exp("mg "+s.k+" v f t c", "VA 5 f5 t{~100} c{n} X W\r\nhello")
		if token(got, 'c') == before {
			s.notef("!! CAS was not bumped")
			s.failures++
		}
		s.exp("mg "+s.k+" v", "VA 5 Z X\r\nhello")
	})

	add("md/invalidate-I-with-T", func(s *session) {
		s.set(s.k, "x", "T100")
		s.exp("md "+s.k+" I T30", "HD")
		s.exp("mg "+s.k+" t", "HD t{~30} X W")
	})

	add("md/T-without-I-ignored", func(s *session) {
		s.set(s.k, "x", "T100")
		s.notef("T without I: the item is deleted, T does nothing")
		s.exp("md "+s.k+" T30", "HD")
		s.exp("mg "+s.k, "EN")
	})

	add("md/invalidate-I-with-E", func(s *session) {
		s.set(s.k, "x")
		s.exp("md "+s.k+" I E4242", "HD")
		s.exp("mg "+s.k+" c", "HD c4242 X W")
	})

	add("md/invalidate-I-on-miss", func(s *session) {
		s.exp("md "+s.k+" I", "NF")
	})

	add("md/invalidate-I-twice", func(s *session) {
		s.set(s.k, "x")
		s.exp("md "+s.k+" I", "HD")
		s.exp("mg "+s.k, "HD X W")
		s.notef("a second invalidation resets the token: the next fetch wins again")
		s.exp("md "+s.k+" I", "HD")
		s.exp("mg "+s.k, "HD X W")
		s.exp("mg "+s.k, "HD Z X")
	})

	add("md/recache-after-invalidate", func(s *session) {
		s.set(s.k, "old")
		s.exp("md "+s.k+" I", "HD")
		cas := token(s.exp("mg "+s.k+" c v", "VA 3 c{n} X W\r\nold"), 'c')
		s.notef("the winner stores with the CAS it saw: the item is fresh again")
		s.expRaw(msReq(s.k, "new", "C"+cas), "HD")
		s.exp("mg "+s.k+" v", "VA 3\r\nnew")
	})

	add("md/recache-after-invalidate-plain-set", func(s *session) {
		s.set(s.k, "old")
		s.exp("md "+s.k+" I", "HD")
		s.exp("mg "+s.k, "HD X W")
		s.notef("a set without C also clears the stale state")
		s.set(s.k, "new")
		s.exp("mg "+s.k+" v", "VA 3\r\nnew")
	})

	add("md/remove-value-x", func(s *session) {
		s.set(s.k, "helloworld", "F99", "T100")
		before := token(s.exp("mg "+s.k+" c", "HD c{n}"), 'c')
		s.exp("md "+s.k+" x", "HD")
		s.notef("the item is replaced by an empty one: client flags 0, TTL unlimited, CAS kept")
		s.exp("mg "+s.k+" v f s t c", "VA 0 f0 s0 t-1 c"+before+"\r\n")
	})

	add("md/remove-value-x-takes-F-T-E", func(s *session) {
		s.set(s.k, "helloworld", "F99", "T100")
		s.notef("the empty item takes its flags, TTL and CAS from F, T and E")
		s.exp("md "+s.k+" x F7 T30 E4444", "HD")
		s.exp("mg "+s.k+" v f t c", "VA 0 f7 t{~30} c4444\r\n")
	})

	add("md/remove-value-x-with-I", func(s *session) {
		s.set(s.k, "hello", "F9")
		s.exp("md "+s.k+" x I", "HD")
		s.notef("a tombstone: empty, stale, win on the next fetch")
		s.exp("mg "+s.k+" v f", "VA 0 f0 X W\r\n")
	})

	add("md/remove-value-x-on-miss", func(s *session) {
		s.exp("md "+s.k+" x", "NF")
	})

	add("md/cas-C-with-I", func(s *session) {
		s.set(s.k, "x")
		cas := token(s.exp("mg "+s.k+" c", "HD c{n}"), 'c')
		s.exp(fmt.Sprintf("md %s I C%s", s.k, "1"), "EX")
		s.exp(fmt.Sprintf("md %s I C%s", s.k, cas), "HD")
		s.exp("mg "+s.k, "HD X W")
	})
}
