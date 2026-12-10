// Command probe is a tiny service for Entropy to break in the Synapse demo.
// GET /ping (and /health) sends PING to Redis through Entropy's proxy and
// answers 200 "PONG", or 503 when Redis can't be reached within a second.
//
//	go run ./examples/entropy/probe            # listens on 127.0.0.1:18090, Redis at 127.0.0.1:6379
package main

import (
	"bufio"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:18090", "listen address")
	redis := flag.String("redis", "127.0.0.1:6379", "Redis address (Entropy's proxy)")
	flag.Parse()

	ping := func(w http.ResponseWriter, _ *http.Request) {
		if err := pingRedis(*redis); err != nil {
			http.Error(w, "redis unavailable: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "PONG")
	}
	http.HandleFunc("GET /ping", ping)
	http.HandleFunc("GET /health", ping)
	log.Printf("probe listening on %s, Redis at %s", *addr, *redis)
	log.Fatal(http.ListenAndServe(*addr, nil))
}

func pingRedis(addr string) error {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if _, err := conn.Write([]byte("PING\r\n")); err != nil {
		return err
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return err
	}
	if strings.TrimSpace(line) != "+PONG" {
		return fmt.Errorf("unexpected reply %q", strings.TrimSpace(line))
	}
	return nil
}
