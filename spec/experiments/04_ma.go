package main

import "fmt"

// Meta Arithmetic (ma).
func init() {
	add("ma/increment", func(s *session) {
		s.set(s.k, "10")
		s.exp("ma "+s.k, "HD")
		s.exp("ma "+s.k+" v", "VA 2\r\n12")
		s.exp("ma "+s.k+" v D5", "VA 2\r\n17")
		s.exp("ma "+s.k+" v MI D3", "VA 2\r\n20")
		s.exp("ma "+s.k+" v M+", "VA 2\r\n21")
	})

	add("ma/decrement", func(s *session) {
		s.set(s.k, "10")
		s.exp("ma "+s.k+" v MD", "VA 1\r\n9")
		s.exp("ma "+s.k+" v M- D4", "VA 1\r\n5")
		s.notef("decrement stops at 0")
		s.exp("ma "+s.k+" v MD D100", "VA 1\r\n0")
		s.exp("ma "+s.k+" v MD", "VA 1\r\n0")
	})

	add("ma/decrement-pads-stored-value", func(s *session) {
		s.set(s.k, "100")
		s.exp("ma "+s.k+" v MD", "VA 2\r\n99")
		s.notef("the response has the number; the stored value keeps its length, padded with spaces")
		s.exp("mg "+s.k+" v", "VA 3\r\n99 ")
		s.notef("which still parses as a number")
		s.exp("ma "+s.k+" v", "VA 3\r\n100")
	})

	add("ma/increment-grows-value", func(s *session) {
		s.set(s.k, "99")
		s.exp("ma "+s.k+" v", "VA 3\r\n100")
		s.exp("mg "+s.k+" v s", "VA 3 s3\r\n100")
	})

	add("ma/overflow-wraps", func(s *session) {
		s.set(s.k, "18446744073709551615")
		s.exp("ma "+s.k+" v", "VA 1\r\n0")
		s.set(s.k, "18446744073709551610")
		s.exp("ma "+s.k+" v D10", "VA 1\r\n4")
	})

	add("ma/value-above-uint64", func(s *session) {
		s.set(s.k, "18446744073709551616")
		s.exp("ma "+s.k+" v", "CLIENT_ERROR cannot increment or decrement non-numeric value")
		s.expOpen()
	})

	add("ma/non-numeric-value", func(s *session) {
		s.set(s.k, "hello")
		s.exp("ma "+s.k+" v", "CLIENT_ERROR cannot increment or decrement non-numeric value")
		s.notef("the connection stays usable")
		s.expOpen()
		s.set(s.k+"-neg", "-5")
		s.exp("ma "+s.k+"-neg v", "CLIENT_ERROR cannot increment or decrement non-numeric value")
		s.set(s.k+"-empty", "")
		s.exp("ma "+s.k+"-empty v", "CLIENT_ERROR cannot increment or decrement non-numeric value")
		s.set(s.k+"-spaces", "   ")
		s.exp("ma "+s.k+"-spaces v", "CLIENT_ERROR cannot increment or decrement non-numeric value")
	})

	add("ma/leading-zeros-and-spaces", func(s *session) {
		s.set(s.k, "007")
		s.exp("ma "+s.k+" v", "VA 1\r\n8")
		s.set(s.k+"-sp", " 7")
		s.exp("ma "+s.k+"-sp v", "VA 1\r\n8")
	})

	add("ma/miss", func(s *session) {
		s.exp("ma "+s.k+" v", "NF")
		s.exp("ma "+s.k+" O1 k", "NF O1 k"+s.k)
	})

	add("ma/autovivify-N", func(s *session) {
		s.notef("N creates the item on a miss, with J as the value (default 0); the delta is not applied")
		s.exp("ma "+s.k+" v N60 t", "VA 1 t{~60}\r\n0")
		s.exp("ma "+s.k+" v N60", "VA 1\r\n1")
		s.exp("ma "+s.k+"-j v N60 J100 D5", "VA 3\r\n100")
		s.exp("ma "+s.k+"-j v N60 J100 D5", "VA 3\r\n105")
		s.exp("ma "+s.k+"-dec v N60 J100 MD", "VA 3\r\n100")
	})

	add("ma/autovivify-N-without-v", func(s *session) {
		s.exp("ma "+s.k+" N60", "HD")
		s.exp("mg "+s.k+" v", "VA 1\r\n0")
	})

	add("ma/J-without-N", func(s *session) {
		s.exp("ma "+s.k+" v J100", "NF")
	})

	add("ma/return-flags", func(s *session) {
		s.set(s.k, "1", "T100")
		s.exp("ma "+s.k+" t c k O7 v", "VA 1 t{~100} c{n} k"+s.k+" O7\r\n2")
		s.notef("f, s, h, l are accepted and return nothing")
		s.exp("ma "+s.k+" f s h l", "HD")
	})

	add("ma/ttl-T", func(s *session) {
		s.set(s.k, "1")
		s.notef("flags are applied in token order: t before T shows the old TTL")
		s.exp("ma "+s.k+" t T30", "HD t-1")
		s.exp("mg "+s.k+" t", "HD t{~30}")
		s.exp("ma "+s.k+" T60 t", "HD t{~60}")
		s.exp("mg "+s.k+" t", "HD t{~60}")
	})

	add("ma/cas-C", func(s *session) {
		s.set(s.k, "1")
		cas := token(s.exp("mg "+s.k+" c", "HD c{n}"), 'c')
		s.exp("ma "+s.k+" C1 v", "EX")
		got := s.exp(fmt.Sprintf("ma %s C%s v c", s.k, cas), "VA 1 c{n}\r\n2")
		if token(got, 'c') == cas {
			s.notef("!! CAS was not changed")
			s.failures++
		}
		s.exp(fmt.Sprintf("ma %s C%s v", s.k, cas), "EX")
	})

	add("ma/explicit-cas-E", func(s *session) {
		s.set(s.k, "1")
		s.exp("ma "+s.k+" E5555 c", "HD c5555")
		s.exp("ma "+s.k+"-viv N60 E6666 c", "HD c6666")
	})

	add("ma/quiet-q", func(s *session) {
		s.set(s.k, "1")
		s.notef("q hides HD and VA alike (unlike mg); NF and EX are returned")
		s.send("ma " + s.k + " q\r\nma " + s.k + " q v\r\nma " + s.k + "-miss q\r\nma " + s.k + " q C1\r\nmn\r\n")
		s.expRead("NF")
		s.expRead("EX")
		s.expRead("MN")
		s.notef("both increments were applied")
		s.exp("mg "+s.k+" v", "VA 1\r\n3")
	})

	add("ma/invalid-tokens", func(s *session) {
		s.set(s.k, "1")
		s.notef("ma reports every flag parsing error as one generic message")
		s.exp("ma "+s.k+" Dabc", "CLIENT_ERROR invalid or duplicate flag")
		s.exp("ma "+s.k+" D-1", "CLIENT_ERROR invalid or duplicate flag")
		s.exp("ma "+s.k+" N60 Jabc", "CLIENT_ERROR invalid or duplicate flag")
		s.exp("ma "+s.k+" MI MD", "CLIENT_ERROR invalid or duplicate flag")
		s.exp("ma "+s.k+" v v", "CLIENT_ERROR invalid or duplicate flag")
		s.exp("ma "+s.k+" a", "CLIENT_ERROR invalid or duplicate flag")
		s.exp("ma "+s.k+" MX", "CLIENT_ERROR invalid mode for ma M token")
		s.exp("ma "+s.k+" Mi", "CLIENT_ERROR invalid mode for ma M token")
		s.notef("a flag that is not a letter fails earlier, in the request parser")
		s.exp("ma "+s.k+" @", "CLIENT_ERROR bad command line format")
		s.notef("none of these closes the connection")
		s.expOpen()
		s.exp("mg "+s.k+" v", "VA 1\r\n1")
	})

	add("ma/delta-max-uint64", func(s *session) {
		s.set(s.k, "0")
		s.exp("ma "+s.k+" v D18446744073709551615", "VA 20\r\n18446744073709551615")
		s.exp("ma "+s.k+" v D18446744073709551616", "CLIENT_ERROR invalid or duplicate flag")
	})
}
