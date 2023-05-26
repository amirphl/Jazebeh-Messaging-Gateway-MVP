// A local test double, not a Candoo protocol guarantee. Never use as a real provider.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

type msg struct {
	Correlation int64  `json:"customerId"`
	Source      string `json:"srcNum"`
	Recipient   string `json:"recipient"`
	Body        string `json:"body"`
}
type result struct {
	Correlation int64  `json:"customerId"`
	ID          int64  `json:"messageId"`
	Status      string `json:"status"`
	Code        int    `json:"statusCode"`
}

func main() {
	addr := flag.String("listen", "127.0.0.1:18081", "local test address")
	delay := flag.Duration("delay", 10*time.Millisecond, "simulated provider latency")
	providerStatus := flag.Int("provider-status", 1, "status code returned by status endpoints")
	flag.Parse()
	statusNames := map[int]string{0: "ENQUEUED", 1: "DELIVERED", 2: "PENDING", 3: "FAILED", 4: "BLACKLISTED", 7: "REJECTED"}
	statusName, ok := statusNames[*providerStatus]
	if !ok {
		log.Fatal("unsupported provider-status")
	}
	var mu sync.Mutex
	byCustomer := map[int64]result{}
	byID := map[int64]result{}
	var seq int64 = 1000000
	h := http.NewServeMux()
	send := func(w http.ResponseWriter, r *http.Request) {
		var m []msg
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&m) != nil || len(m) == 0 || len(m) > 100 {
			http.Error(w, "bad batch", 400)
			return
		}
		time.Sleep(*delay)
		out := make([]result, 0, len(m))
		mu.Lock()
		for _, item := range m {
			seq++
			x := result{item.Correlation, seq, "ACCEPTED", 200}
			byCustomer[item.Correlation] = x
			byID[seq] = x
			out = append(out, x)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}
	status := func(byMsg bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var ids []int64
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&ids) != nil {
				http.Error(w, "bad IDs", 400)
				return
			}
			out := make([]result, 0, len(ids))
			mu.Lock()
			for _, id := range ids {
				x, ok := byCustomer[id]
				if byMsg {
					x, ok = byID[id]
				}
				if ok {
					x.Status = statusName
					x.Code = *providerStatus
					out = append(out, x)
				} else if byMsg {
					out = append(out, result{ID: id, Status: "NOT FOUND", Code: -1})
				} else {
					out = append(out, result{Correlation: id, Status: "NOT FOUND", Code: -1})
				}
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		}
	}
	h.HandleFunc("POST /api/v3.0.1/send", send)
	h.HandleFunc("POST /api/v3.0.1/get-status-customer-id", status(false))
	h.HandleFunc("POST /api/v3.0.1/get-status", status(true))
	h.HandleFunc("POST /api/v3.0.1/get-status-archive/{date}", status(true))
	h.HandleFunc("GET /api/v3.0.1/inbound-messages", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"inboundMessages":[],"currentPage":0,"totalPages":0,"totalItems":0}`)
	})
	h.HandleFunc("POST /api/v3.0.1/balance", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "100000") })
	s := &http.Server{Addr: *addr, Handler: h, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("Mock Candoo only: %s", *addr)
	log.Fatal(s.ListenAndServe())
}
