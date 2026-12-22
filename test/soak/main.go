// Command soak is the workload behind scripts/soak.sh: a deterministic
// stand-in for a model API, and a load generator that measures what a client
// sees through ELIDA or straight to the stand-in.
//
//	soak upstream -listen 127.0.0.1:18700
//	soak load -target http://127.0.0.1:18701 -rate 50 -duration 60s -out run.jsonl
//
// It uses only the standard library and synthetic content.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: soak upstream|load [flags]")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "upstream":
		runUpstream(os.Args[2:])
	case "load":
		os.Exit(runLoad(os.Args[2:]))
	default:
		fmt.Fprintln(os.Stderr, "usage: soak upstream|load [flags]")
		os.Exit(2)
	}
}

// ---------------------------------------------------------------- upstream

// runUpstream serves a fixed reply to every chat request. A request whose
// body asks for a stream gets the reply as server-sent events. POST
// /_stall?seconds=N makes every reply that starts in the next N seconds hang
// until the window ends, which is how a stalled backend is simulated.
func runUpstream(args []string) {
	fs := flag.NewFlagSet("upstream", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:18700", "address to listen on")
	replyBytes := fs.Int("reply-bytes", 600, "size of the reply text")
	chunks := fs.Int("chunks", 8, "events in a streamed reply")
	chunkGap := fs.Duration("chunk-gap", 2*time.Millisecond, "pause between streamed events")
	_ = fs.Parse(args)

	var stallUntil atomic.Int64
	var served atomic.Int64
	text := strings.Repeat("synthetic reply text. ", *replyBytes/22+1)[:*replyBytes]
	plain, _ := json.Marshal(map[string]any{
		"id": "msg_soak", "type": "message", "role": "assistant", "model": "soak-model",
		"content":     []map[string]string{{"type": "text", "text": text}},
		"stop_reason": "end_turn",
		"usage":       map[string]int{"input_tokens": 40, "output_tokens": 120},
	})
	piece := text[:len(text) / *chunks]

	mux := http.NewServeMux()
	mux.HandleFunc("/_stall", func(w http.ResponseWriter, r *http.Request) {
		seconds, _ := strconv.Atoi(r.URL.Query().Get("seconds"))
		stallUntil.Store(time.Now().Add(time.Duration(seconds) * time.Second).UnixNano())
		_, _ = fmt.Fprintf(w, "stalling for %ds\n", seconds)
	})
	mux.HandleFunc("/_served", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "%d\n", served.Load())
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if until := stallUntil.Load(); until > time.Now().UnixNano() {
			select {
			case <-time.After(time.Until(time.Unix(0, until))):
			case <-r.Context().Done():
				return
			}
		}
		served.Add(1)
		if !bytes.Contains(body, []byte(`"stream":true`)) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(plain)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for i := 0; i < *chunks; i++ {
			event, _ := json.Marshal(map[string]any{"type": "content_block_delta", "index": 0,
				"delta": map[string]string{"type": "text_delta", "text": piece}})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(*chunkGap)
		}
		_, _ = fmt.Fprint(w, "data: {\"type\":\"message_stop\"}\n\n")
	})
	server := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if err := server.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// -------------------------------------------------------------------- load

type sample struct {
	total, firstByte time.Duration
	status           int
	failed           bool
	stream           bool
}

// window collects the samples of one reporting interval.
type window struct {
	mu      sync.Mutex
	samples []sample
}

func (w *window) add(s sample) {
	w.mu.Lock()
	w.samples = append(w.samples, s)
	w.mu.Unlock()
}

func (w *window) take() []sample {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.samples
	w.samples = nil
	return out
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(float64(len(sorted))*p+0.5) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(sorted) {
		i = len(sorted) - 1
	}
	return sorted[i]
}

type report struct {
	Label         string         `json:"label"`
	Kind          string         `json:"kind"` // "interval" or "summary"
	ElapsedSec    float64        `json:"elapsed_sec"`
	Sent          int            `json:"sent"`
	OK            int            `json:"ok"`
	Errors        int            `json:"errors"`
	Statuses      map[string]int `json:"statuses,omitempty"`
	Dropped       int64          `json:"dropped"` // not sent: every worker was busy
	PerSec        float64        `json:"per_sec"`
	P50Ms         float64        `json:"p50_ms"`
	P95Ms         float64        `json:"p95_ms"`
	P99Ms         float64        `json:"p99_ms"`
	FirstP50Ms    float64        `json:"first_byte_p50_ms"`
	FirstP95Ms    float64        `json:"first_byte_p95_ms"`
	StreamP95Ms   float64        `json:"stream_p95_ms"`
	RSSKB         int64          `json:"rss_kb,omitempty"`
	ActiveSess    int64          `json:"active_sessions"`
	HeapLiveBytes uint64         `json:"heap_live_bytes,omitempty"`
	Goroutines    uint64         `json:"goroutines,omitempty"`
	ControlError  string         `json:"control_error,omitempty"`
}

func summarize(label, kind string, elapsed, span time.Duration, samples []sample) report {
	r := report{Label: label, Kind: kind, ElapsedSec: elapsed.Seconds(), Sent: len(samples), Statuses: map[string]int{}}
	var totals, firsts, streams []float64
	for _, s := range samples {
		key := strconv.Itoa(s.status)
		if s.failed && s.status == 0 {
			key = "transport"
		}
		r.Statuses[key]++
		if s.failed {
			r.Errors++
			continue
		}
		r.OK++
		ms := float64(s.total.Microseconds()) / 1000
		totals = append(totals, ms)
		firsts = append(firsts, float64(s.firstByte.Microseconds())/1000)
		if s.stream {
			streams = append(streams, ms)
		}
	}
	sort.Float64s(totals)
	sort.Float64s(firsts)
	sort.Float64s(streams)
	if span > 0 {
		r.PerSec = float64(r.OK) / span.Seconds()
	}
	r.P50Ms, r.P95Ms, r.P99Ms = percentile(totals, 0.50), percentile(totals, 0.95), percentile(totals, 0.99)
	r.FirstP50Ms, r.FirstP95Ms = percentile(firsts, 0.50), percentile(firsts, 0.95)
	r.StreamP95Ms = percentile(streams, 0.95)
	return r
}

func rssKB(pidFile string) int64 {
	raw, err := os.ReadFile(pidFile) // #nosec G304 -- a path the operator of this tool passes
	if err != nil {
		return 0
	}
	pid := strings.TrimSpace(string(raw))
	if _, convErr := strconv.Atoi(pid); convErr != nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-o", "rss=", "-p", pid).Output() // #nosec G204 -- pid is checked to be a number
	if err != nil {
		return 0
	}
	kb, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return kb
}

func (r *report) sampleControl(client *http.Client, control string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, control+"/control/stats?runtime=1", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("control stats returned HTTP %d", resp.StatusCode)
	}
	var stats struct {
		Active        *int64  `json:"active"`
		HeapLiveBytes *uint64 `json:"heap_live_bytes"`
		Goroutines    uint64  `json:"goroutines"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		return err
	}
	if stats.Active == nil || *stats.Active < 0 || stats.HeapLiveBytes == nil || stats.Goroutines == 0 {
		return fmt.Errorf("incomplete control stats")
	}
	r.ActiveSess, r.HeapLiveBytes, r.Goroutines = *stats.Active, *stats.HeapLiveBytes, stats.Goroutines
	return nil
}

func runLoad(args []string) int {
	fs := flag.NewFlagSet("load", flag.ExitOnError)
	target := fs.String("target", "", "base URL to send chat requests to")
	label := fs.String("label", "run", "name recorded with every line")
	duration := fs.Duration("duration", time.Minute, "how long to send for")
	rate := fs.Float64("rate", 50, "requests started per second")
	concurrency := fs.Int("concurrency", 64, "most requests in flight at once")
	sessions := fs.Int("sessions", 200, "distinct session IDs the requests rotate through")
	streamEvery := fs.Int("stream-every", 2, "every Nth request asks for a stream (0: none)")
	promptBytes := fs.Int("prompt-bytes", 400, "size of the prompt text")
	interval := fs.Duration("interval", 10*time.Second, "reporting interval")
	out := fs.String("out", "", "append one JSON line per interval and a summary here")
	pidFile := fs.String("pid-file", "", "file holding ELIDA's pid, to sample its memory")
	control := fs.String("control", "", "ELIDA control URL, to sample active sessions")
	_ = fs.Parse(args)
	if *target == "" {
		fmt.Fprintln(os.Stderr, "soak load: -target is required")
		return 2
	}

	sink := io.Writer(os.Stdout)
	if *out != "" {
		f, err := os.OpenFile(*out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- a path the operator passes
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer func() { _ = f.Close() }()
		sink = f
	}
	emit := func(r report) {
		line, _ := json.Marshal(r)
		_, _ = sink.Write(append(line, '\n'))
	}

	transport := &http.Transport{MaxIdleConns: *concurrency * 2, MaxIdleConnsPerHost: *concurrency * 2, IdleConnTimeout: 90 * time.Second}
	client := &http.Client{Transport: transport, Timeout: 120 * time.Second}
	prompt := strings.Repeat("a plain synthetic sentence for the workload. ", *promptBytes/45+1)[:*promptBytes]

	var current, all window
	var dropped atomic.Int64
	work := make(chan int, *concurrency)
	var workers sync.WaitGroup
	for i := 0; i < *concurrency; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for n := range work {
				s := oneRequest(client, *target, n, *sessions, *streamEvery, prompt)
				current.add(s)
				all.add(s)
			}
		}()
	}

	ctx, cancel := context.WithTimeout(context.Background(), *duration)
	defer cancel()
	start := time.Now()
	reporting := make(chan struct{})
	go func() {
		defer close(reporting)
		ticker := time.NewTicker(*interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r := summarize(*label, "interval", time.Since(start), *interval, current.take())
				r.Dropped = dropped.Load()
				if *pidFile != "" {
					r.RSSKB = rssKB(*pidFile)
				}
				if *control != "" {
					if err := r.sampleControl(client, *control); err != nil {
						r.ControlError = err.Error()
					}
				}
				emit(r)
			}
		}
	}()

	gap := time.Duration(float64(time.Second) / *rate)
	ticker := time.NewTicker(gap)
	n := 0
send:
	for {
		select {
		case <-ctx.Done():
			break send
		case <-ticker.C:
			select {
			case work <- n:
				n++
			default:
				dropped.Add(1) // open loop: a slow server does not slow the arrivals
			}
		}
	}
	ticker.Stop()
	close(work)
	workers.Wait()
	<-reporting

	final := summarize(*label, "summary", time.Since(start), time.Since(start), all.take())
	final.Dropped = dropped.Load()
	if *pidFile != "" {
		final.RSSKB = rssKB(*pidFile)
	}
	emit(final)
	if sink != os.Stdout {
		line, _ := json.Marshal(final)
		fmt.Println(string(line))
	}
	return 0
}

func oneRequest(client *http.Client, target string, n, sessions, streamEvery int, prompt string) sample {
	stream := streamEvery > 0 && n%streamEvery == 0
	body := fmt.Sprintf(`{"model":"soak-model","max_tokens":256,"stream":%t,"messages":[{"role":"user","content":%q}]}`, stream, prompt)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, target+"/v1/messages", strings.NewReader(body))
	if err != nil {
		return sample{failed: true}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", fmt.Sprintf("soak-%d", n%sessions))
	req.Header.Set("x-api-key", "synthetic-not-a-key")
	req.Header.Set("anthropic-version", "2023-06-01")

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return sample{failed: true, stream: stream}
	}
	defer func() { _ = resp.Body.Close() }()
	reader := bufio.NewReader(resp.Body)
	_, err = reader.ReadByte()
	first := time.Since(start)
	if err == nil {
		_, err = io.Copy(io.Discard, reader)
	}
	return sample{total: time.Since(start), firstByte: first, status: resp.StatusCode,
		failed: err != nil || resp.StatusCode != http.StatusOK, stream: stream}
}
