// Command receiver is the demo destination for Synapse deliveries. It logs
// every delivery and answers 200, or whatever status it was told to fail with.
//
//	go run ./examples/entropy/receiver                       # listens on 127.0.0.1:18099
//	curl -X POST 'http://127.0.0.1:18099/control?fail=503'    # from now on answer 503
//	curl -X POST 'http://127.0.0.1:18099/control?fail=0'      # back to 200
//	curl http://127.0.0.1:18099/received                      # deliveries so far, as JSON
package main

import (
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type delivery struct {
	At         time.Time       `json:"at"`
	EventID    string          `json:"event_id"`
	DeliveryID string          `json:"delivery_id"`
	Attempt    string          `json:"attempt"`
	Signature  string          `json:"signature"`
	Status     int             `json:"answered"`
	Body       json.RawMessage `json:"body"`
}

func main() {
	addr := flag.String("addr", "127.0.0.1:18099", "listen address")
	flag.Parse()

	var failWith atomic.Int32
	var mu sync.Mutex
	var received []delivery

	http.HandleFunc("POST /hook", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		status := http.StatusOK
		if s := int(failWith.Load()); s != 0 {
			status = s
		}
		d := delivery{At: time.Now().UTC(), EventID: r.Header.Get("Synapse-Event-Id"), DeliveryID: r.Header.Get("Synapse-Delivery-Id"),
			Attempt: r.Header.Get("Synapse-Attempt"), Signature: r.Header.Get("Synapse-Signature"), Status: status, Body: body}
		if !json.Valid(body) {
			d.Body = nil
		}
		mu.Lock()
		received = append(received, d)
		mu.Unlock()
		log.Printf("delivery event=%s attempt=%s -> %d", d.EventID, d.Attempt, status)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"received":true}`))
	})
	http.HandleFunc("POST /control", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.Atoi(r.URL.Query().Get("fail"))
		if err != nil || (n != 0 && (n < 400 || n > 599)) {
			http.Error(w, "fail must be 0 or an HTTP error status", http.StatusBadRequest)
			return
		}
		failWith.Store(int32(n))
		log.Printf("now answering %d", map[bool]int{true: 200, false: n}[n == 0])
	})
	http.HandleFunc("GET /received", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(received)
	})
	log.Printf("receiver listening on %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, nil))
}
