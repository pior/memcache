// Command experiments checks the meta protocol behaviour that spec/ documents
// against a live memcached, and prints a wire transcript of every case.
//
// Every case opens its own connection and uses its own keys. A case fails when
// a response differs from what the spec documents; the transcript then shows
// the expected pattern under "!! want". The run exits 1 if any case failed.
//
//	go run . -addr 127.0.0.1:11211 [-run substring]
//
// The server must be dedicated to the run: it is flushed first, and some cases
// depend on the default memcached settings (1MB item size, no -C).
package main

import (
	"bufio"
	"flag"
	"fmt"
	"net"
	"os"
	"strings"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:11211", "memcached address")
	run := flag.String("run", "", "only run the cases whose id contains this")
	flag.Parse()

	fmt.Printf("# memcached %s at %s\n\n", serverVersion(*addr), *addr)

	failed := 0
	ran := 0
	for _, c := range cases {
		if !strings.Contains(c.id, *run) {
			continue
		}
		ran++
		s := newSession(*addr, c.id)
		c.fn(s)
		s.close()

		status := "PASS"
		if s.failures > 0 {
			status = "FAIL"
			failed++
		}
		fmt.Printf("=== %s %s\n%s\n", status, c.id, s.log.String())
	}

	fmt.Printf("# %d cases, %d failed\n", ran, failed)
	if failed > 0 {
		os.Exit(1)
	}
}

// serverVersion also flushes the server, so that every run starts empty.
func serverVersion(addr string) string {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dial %s: %v\n", addr, err)
		os.Exit(2)
	}
	defer conn.Close()
	fmt.Fprint(conn, "flush_all\r\nversion\r\n")
	r := bufio.NewReader(conn)
	if line, _ := r.ReadString('\n'); line != "OK\r\n" {
		fmt.Fprintf(os.Stderr, "flush_all: %q\n", line)
		os.Exit(2)
	}
	line, _ := r.ReadString('\n')
	return strings.TrimSpace(strings.TrimPrefix(line, "VERSION "))
}
