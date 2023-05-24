// Run only against an isolated test gateway with provider sending disabled or mocked.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

func main() {
	base := flag.String("url", "http://127.0.0.1:8080/v1", "gateway base URL")
	sender := flag.String("sender", "", "assigned sender ID")
	batch := flag.Int("batch", 100, "messages/request")
	workers := flag.Int("workers", 8, "concurrent HTTP requests")
	duration := flag.Duration("duration", time.Minute, "test duration")
	confirm := flag.Bool("confirm-mock", false, "I verified that real Candoo sending is disabled or mocked")
	flag.Parse()
	key := os.Getenv("LOADTEST_API_KEY")
	u, e := url.Parse(*base)
	if !*confirm || key == "" || *sender == "" || *batch < 1 || *batch > 1000 || *workers < 1 || *workers > 64 || *duration <= 0 || e != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") {
		fmt.Fprintln(os.Stderr, "Specify -confirm-mock, -sender, LOADTEST_API_KEY and a loopback test URL. Never load-test live Candoo.")
		os.Exit(2)
	}
	var token [8]byte
	if _, e = rand.Read(token[:]); e != nil {
		panic(e)
	}
	prefix := hex.EncodeToString(token[:])
	type message struct {
		Client    string `json:"client_message_id"`
		Sender    string `json:"sender_id"`
		Recipient string `json:"recipient"`
		Body      string `json:"body"`
	}
	tr := &http.Transport{MaxIdleConnsPerHost: *workers, MaxConnsPerHost: *workers}
	client := &http.Client{Timeout: 15 * time.Second, Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var wg sync.WaitGroup
	var mu sync.Mutex
	latencies := []time.Duration{}
	accepted, failed := 0, 0
	start := time.Now()
	end := start.Add(*duration)
	for w := 0; w < *workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			i := 0
			for time.Now().Before(end) {
				i++
				id := fmt.Sprintf("load-%s-%d-%d", prefix, w, i)
				items := make([]message, *batch)
				for j := range items {
					items[j] = message{fmt.Sprintf("%s-%d", id, j), *sender, "989121234567", "LOCAL MOCK LOAD TEST ONLY"}
				}
				var b []byte
				path := "/messages/batch"
				if *batch == 1 {
					b, _ = json.Marshal(items[0])
					path = "/messages"
				} else {
					b, _ = json.Marshal(map[string]any{"messages": items})
				}
				r, _ := http.NewRequest("POST", strings.TrimRight(*base, "/")+path, bytes.NewReader(b))
				r.Header.Set("X-API-Key", key)
				r.Header.Set("Idempotency-Key", id)
				r.Header.Set("Content-Type", "application/json")
				at := time.Now()
				res, e := client.Do(r)
				ok := false
				if e == nil {
					_, _ = io.Copy(io.Discard, res.Body)
					res.Body.Close()
					ok = res.StatusCode == 202
				}
				elapsed := time.Since(at)
				mu.Lock()
				if ok {
					accepted += *batch
					latencies = append(latencies, elapsed)
				} else {
					failed++
				}
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	fmt.Printf("accepted_messages=%d failed_requests=%d accepted_messages_per_second=%.2f\n", accepted, failed, float64(accepted)/time.Since(start).Seconds())
	if len(latencies) > 0 {
		for _, p := range []float64{.50, .95, .99} {
			i := int(p * float64(len(latencies)-1))
			fmt.Printf("p%.0f=%s\n", p*100, latencies[i])
		}
	}
	if failed > 0 {
		os.Exit(1)
	}
}
