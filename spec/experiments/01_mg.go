package main

import (
	"fmt"
	"time"
)

// Meta Get (mg).
func init() {
	add("mg/hit-no-flags", func(s *session) {
		s.set(s.k, "hello")
		s.exp("mg "+s.k, "HD")
	})

	add("mg/value", func(s *session) {
		s.set(s.k, "hello")
		s.exp("mg "+s.k+" v", "VA 5\r\nhello")
	})

	add("mg/each-return-flag", func(s *session) {
		s.set(s.k, "hello", "F30", "T60")
		s.exp("mg "+s.k+" k", "HD k"+s.k)
		s.exp("mg "+s.k+" c", "HD c{n}")
		s.exp("mg "+s.k+" f", "HD f30")
		s.exp("mg "+s.k+" s", "HD s5")
		s.exp("mg "+s.k+" t", "HD t{n}")
		s.exp("mg "+s.k+" h", "HD h{n}")
		s.exp("mg "+s.k+" l", "HD l{n}")
		s.exp("mg "+s.k+" Oabc", "HD Oabc")
	})

	add("mg/flags-returned-in-request-order", func(s *session) {
		s.set(s.k, "hello", "F30", "T60")
		s.exp("mg "+s.k+" k f c t s v", "VA 5 k"+s.k+" f30 c{n} t{n} s5\r\nhello")
		s.exp("mg "+s.k+" v s t c f k", "VA 5 s5 t{n} c{n} f30 k"+s.k+"\r\nhello")
		s.exp("mg "+s.k+" O1 s q k", "HD O1 s5 k"+s.k)
	})

	add("mg/client-flags-full-uint32", func(s *session) {
		s.set(s.k, "x", "F4294967295")
		s.exp("mg "+s.k+" f", "HD f4294967295")
	})

	add("mg/ttl-unlimited-is-minus-one", func(s *session) {
		s.set(s.k, "x")
		s.exp("mg "+s.k+" t", "HD t-1")
	})

	add("mg/miss", func(s *session) {
		s.exp("mg "+s.k+" v", "EN")
		s.exp("mg "+s.k, "EN")
	})

	add("mg/miss-reflects-only-O-and-k", func(s *session) {
		s.exp("mg "+s.k+" v s t c f O123 k", "EN O123 k"+s.k)
	})

	add("mg/quiet-hides-miss-only", func(s *session) {
		s.notef("miss: EN is suppressed, mn proves the server moved on")
		s.send("mg " + s.k + " v q\r\nmn\r\n")
		s.expRead("MN")
		s.set(s.k, "hello")
		s.notef("hits are still returned, with or without v")
		s.send("mg " + s.k + " v q\r\nmg " + s.k + " q\r\nmn\r\n")
		s.expRead("VA 5\r\nhello")
		s.expRead("HD")
		s.expRead("MN")
	})

	add("mg/touch-T-updates-ttl", func(s *session) {
		s.set(s.k, "x", "T100")
		s.notef("t is evaluated in token order: before T it shows the old TTL, after T the new one")
		s.exp("mg "+s.k+" t T30", "HD t{~100}")
		s.exp("mg "+s.k+" T60 t", "HD t{~60}")
		s.exp("mg "+s.k+" t", "HD t{~60}")
		s.notef("T0 makes the item unlimited")
		s.exp("mg "+s.k+" T0 t", "HD t-1")
	})

	add("mg/touch-T-on-miss", func(s *session) {
		s.exp("mg "+s.k+" T30", "EN")
	})

	add("mg/hit-before-h", func(s *session) {
		s.set(s.k, "x")
		s.notef("h reports the state before this request")
		s.exp("mg "+s.k+" h", "HD h0")
		s.exp("mg "+s.k+" h", "HD h1")
		s.notef("a set resets it")
		s.set(s.k, "y")
		s.exp("mg "+s.k+" h", "HD h0")
		s.notef("a fetch without v still counts as a hit")
		s.set(s.k, "z")
		s.exp("mg "+s.k, "HD")
		s.exp("mg "+s.k+" h", "HD h1")
	})

	add("mg/last-access-l", func(s *session) {
		s.set(s.k, "x")
		s.exp("mg "+s.k+" l", "HD l0")
		s.sleep(2100 * time.Millisecond)
		s.notef("l reports the time before this request")
		got := s.exp("mg "+s.k+" l", "HD l{~3}")
		s.notef("an access refreshes the time at most once per 60s (ITEM_UPDATE_INTERVAL), so it reads the same")
		s.exp("mg "+s.k+" l", "HD l"+token(got, 'l'))
	})

	add("mg/no-bump-u", func(s *session) {
		s.set(s.k, "x")
		s.sleep(2100 * time.Millisecond)
		s.notef("u neither marks the item fetched nor updates its access time")
		s.exp("mg "+s.k+" u h l v", "VA 1 h0 l{~3}\r\nx")
		s.exp("mg "+s.k+" u h l", "HD h0 l{~3}")
		s.exp("mg "+s.k+" h l", "HD h0 l{~3}")
		s.notef("the access above marked it fetched; its time was refreshed less than 60s ago")
		s.exp("mg "+s.k+" h l", "HD h1 l{~3}")
	})

	add("mg/vivify-N", func(s *session) {
		s.notef("a miss with N creates an empty item and wins")
		s.exp("mg "+s.k+" s v N30 t", "VA 0 s0 t{~30} W\r\n")
		s.notef("later requests see Z, with or without N")
		s.exp("mg "+s.k+" v N30", "VA 0 Z\r\n")
		s.exp("mg "+s.k+" c", "HD c{n} Z")
		s.notef("a set clears the token")
		s.set(s.k, "fresh")
		s.exp("mg "+s.k+" v N30", "VA 5\r\nfresh")
	})

	add("mg/vivify-N-ttl-depends-on-token-order", func(s *session) {
		s.notef("flags are applied in token order: a t before N sees the stub before N sets its TTL")
		s.exp("mg "+s.k+" t N30", "HD t-1 W")
		s.exp("mg "+s.k+" t", "HD t{~30} Z")
	})

	add("mg/vivify-N-without-v", func(s *session) {
		s.exp("mg "+s.k+" N30", "HD W")
		s.exp("mg "+s.k+" N30", "HD Z")
	})

	add("mg/vivify-N-uses-E-cas", func(s *session) {
		s.exp("mg "+s.k+" N30 E777 c", "HD c777 W")
	})

	add("mg/vivify-N-stub-expires", func(s *session) {
		s.exp("mg "+s.k+" N1", "HD W")
		s.sleep(2500 * time.Millisecond)
		s.notef("the stub expired with its TTL, the next N wins again")
		s.exp("mg "+s.k+" N1", "HD W")
	})

	add("mg/vivify-N-quiet", func(s *session) {
		s.notef("q does not hide a vivify: the created item is a hit")
		s.send("mg " + s.k + " N30 q\r\nmn\r\n")
		s.expRead("HD W")
		s.expRead("MN")
	})

	add("mg/recache-R", func(s *session) {
		s.set(s.k, "x", "T10")
		s.notef("remaining TTL 10 >= 5: no win")
		s.exp("mg "+s.k+" R5 t", "HD t{~10}")
		s.notef("remaining TTL 10 < 30: win, then Z for everyone else")
		s.exp("mg "+s.k+" R30 t", "HD t{~10} W")
		s.exp("mg "+s.k+" R30 t", "HD t{~10} Z")
		s.exp("mg "+s.k+" t", "HD t{~10} Z")
	})

	add("mg/recache-R-ignores-unlimited-ttl", func(s *session) {
		s.set(s.k, "x")
		s.exp("mg "+s.k+" R30", "HD")
	})

	add("mg/conditional-fetch-C", func(s *session) {
		s.set(s.k, "hello", "T100")
		cas := token(s.exp("mg "+s.k+" c", "HD c{n}"), 'c')
		s.notef("C matching: the value is withheld and the status is HD")
		s.exp(fmt.Sprintf("mg %s v C%s", s.k, cas), "HD")
		s.exp(fmt.Sprintf("mg %s v c s C%s", s.k, cas), "HD c"+cas+" s5")
		s.notef("C not matching: the value is sent")
		s.exp(fmt.Sprintf("mg %s v C%s", s.k, "1"), "VA 5\r\nhello")
		s.notef("other flags apply either way: T updates the TTL on a match")
		s.exp(fmt.Sprintf("mg %s v C%s T30 t", s.k, cas), "HD t{~30}")
		s.notef("C without v changes nothing")
		s.exp(fmt.Sprintf("mg %s C%s", s.k, cas), "HD")
		s.exp(fmt.Sprintf("mg %s C%s", s.k, "1"), "HD")
		s.notef("C on a miss")
		s.exp(fmt.Sprintf("mg %s-missing v C%s", s.k, cas), "EN")
	})

	add("mg/proxy-hints-P-L-ignored", func(s *session) {
		s.set(s.k, "x")
		s.exp("mg "+s.k+" Pfoo Lbar v", "VA 1\r\nx")
	})

	add("mg/accepts-flags-of-other-commands", func(s *session) {
		s.set(s.k, "x")
		s.notef("the flag parser is shared: ms/md/ma flags are accepted and ignored by mg")
		s.exp("mg "+s.k+" F5 M+ D3 J4 I x v", "VA 1\r\nx")
	})

	add("mg/opaque-is-any-token", func(s *session) {
		s.set(s.k, "x")
		s.exp("mg "+s.k+" O", "HD O")
		s.exp("mg "+s.k+" O!@#$%^&*()", "HD O!@#$%^&*()")
	})
}
