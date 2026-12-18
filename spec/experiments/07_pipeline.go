package main

import (
	"fmt"
	"strings"
	"time"
)

// Pipelining.
func init() {
	add("pipeline/responses-in-order", func(s *session) {
		s.send(msReq(s.k+"-1", "v1", "O1") + msReq(s.k+"-2", "v2", "O2") +
			"mg " + s.k + "-1 v O3\r\nmg " + s.k + "-miss v O4\r\nmg " + s.k + "-2 v O5\r\nmd " + s.k + "-1 O6\r\nma " + s.k + "-2 O7\r\nmn\r\n")
		s.expRead("HD O1")
		s.expRead("HD O2")
		s.expRead("VA 2 O3\r\nv1")
		s.expRead("EN O4")
		s.expRead("VA 2 O5\r\nv2")
		s.expRead("HD O6")
		s.expRead("CLIENT_ERROR cannot increment or decrement non-numeric value")
		s.expRead("MN")
	})

	add("pipeline/quiet-batch", func(s *session) {
		s.set(s.k+"-2", "two")
		var b strings.Builder
		for i := range 4 {
			fmt.Fprintf(&b, "mg %s-%d v k q\r\n", s.k, i)
		}
		b.WriteString("mn\r\n")
		s.send(b.String())
		s.expRead("VA 3 k" + s.k + "-2\r\ntwo")
		s.expRead("MN")
	})

	add("pipeline/large-quiet-batch", func(s *session) {
		var b strings.Builder
		for i := range 2000 {
			fmt.Fprintf(&b, "mg %s-%d v q\r\n", s.k, i)
		}
		b.WriteString("mn\r\n")
		s.notef("2000 quiet misses in one write (%d bytes), then mn", b.Len())
		s.send(b.String())
		s.expRead("MN")
	})

	add("pipeline/split-payload", func(s *session) {
		s.notef("the payload may arrive in pieces")
		s.send("ms " + s.k + " 10\r\nhel")
		s.expRead(respTimeout)
		s.send("lowor")
		time.Sleep(100 * time.Millisecond)
		s.send("ld\r")
		time.Sleep(100 * time.Millisecond)
		s.send("\n")
		s.expRead("HD")
		s.exp("mg "+s.k+" v", "VA 10\r\nhelloworld")
	})

	add("pipeline/split-command-line", func(s *session) {
		s.set(s.k, "x")
		s.send("mg " + s.k)
		s.expRead(respTimeout)
		s.send(" v\r")
		time.Sleep(100 * time.Millisecond)
		s.send("\n")
		s.expRead("VA 1\r\nx")
	})
}
