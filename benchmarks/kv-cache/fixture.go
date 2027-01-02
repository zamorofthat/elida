//go:build kv_events

// Synthetic loopback replica for exercising the real proxy and event sockets.
// Counting words is only a fixture for testing accounting and salt separation.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-zeromq/zmq4"
	"github.com/vmihailenco/msgpack/v5"
)

func main() {
	stress := flag.Bool("stress", false, "limit cache and queue long requests")
	cacheOff := flag.Bool("cache-off", false, "disable prefix reuse for diagnostic controls")
	pacingDelay := flag.Bool("pacing-delay", false, "simulate a 60 ms first delta and 60 ms decode tail")
	flag.Parse()
	var busy atomic.Int64
	var order [][32]byte
	pub := zmq4.NewPub(context.Background())
	if err := pub.Listen("tcp://127.0.0.1:0"); err != nil {
		log.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	var mu sync.Mutex
	var seq uint64
	cache := map[[32]byte]bool{}
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "vllm:num_requests_waiting %d\nvllm:kv_cache_usage_perc 0.1\n", max(0, busy.Load()-8))
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MaxTokens int    `json:"max_tokens"`
			Salt      string `json:"cache_salt"`
			Messages  []struct{ Role, Content string }
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Salt) != 64 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if *stress && req.MaxTokens == 256 {
			busy.Add(1)
			defer busy.Add(-1)
			time.Sleep(250 * time.Millisecond)
		} else if *stress && busy.Load() > 8 {
			// The foreground can wait longer than three 100 ms samples.
			// Instant replies hid stale metrics in the first GPU validation.
			time.Sleep(400 * time.Millisecond)
		}
		mu.Lock()
		removed := false
		key := sha256.Sum256([]byte(req.Salt))
		total, cached := 0, 0
		for _, m := range req.Messages {
			key = sha256.Sum256(append(key[:], m.Role+"\x00"+m.Content...))
			total += len(strings.Fields(m.Content))
			if !*cacheOff && cache[key] {
				cached = total
			}
			if *stress && !cache[key] {
				if len(order) >= 32 {
					delete(cache, order[0])
					order = order[1:]
					removed = true
				}
				order = append(order, key)
			}
			cache[key] = true
		}
		seq++
		events := []any{map[string]any{"type": "BlockStored", "block_hashes": []int{1}}}
		if removed || (!*stress && seq%32 == 0) {
			events = append(events, map[string]any{"type": "BlockRemoved", "block_hashes": []int{2}})
		}
		payload, sendErr := msgpack.Marshal([]any{float64(time.Now().Unix()), events, 0})
		if sendErr == nil {
			sendErr = pub.SendMulti(zmq4.NewMsgFrom([]byte("kv"), binary.BigEndian.AppendUint64(nil, seq), payload))
		}
		mu.Unlock()
		if sendErr != nil {
			http.Error(w, "events unavailable", http.StatusInternalServerError)
			return
		}
		if *pacingDelay {
			time.Sleep(60 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n")
		if *pacingDelay {
			if err := http.NewResponseController(w).Flush(); err != nil {
				return
			}
			time.Sleep(60 * time.Millisecond)
		}
		_, _ = fmt.Fprintf(w, "data: {\"object\":\"chat.completion.chunk\",\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":1,\"prompt_tokens_details\":{\"cached_tokens\":%d}}}\n\ndata: [DONE]\n\n", total, cached)
	})
	_, httpPort, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		log.Fatal(err)
	}
	_, eventPort, err := net.SplitHostPort(pub.Addr().String())
	if err != nil {
		log.Fatal(err)
	}
	if _, err := fmt.Println(httpPort, eventPort); err != nil {
		log.Fatal(err)
	}
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.Serve(ln))
}
