package proxy

import (
	"bufio"
	"context"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"elida/internal/config"
	"elida/internal/router"
)

type kvLoad struct {
	expires      time.Time
	queue, usage float64
}

var kvHTTP = &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Keep sampling even when a queued turn lasts longer than the sample TTL.
// Each configured replica has at most one scrape in flight, independent of
// traffic and other replicas. Never hold the routing lock across HTTP.
func (k *kvRouter) startMetrics(backends map[string]config.BackendConfig) {
	ctx, cancel := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	k.stopMetrics = func() {
		cancel()
		workers.Wait()
	}
	for name, b := range backends {
		if b.KVGroup == "" || b.MetricsURL == "" {
			continue
		}
		workers.Go(func() {
			ticker := time.NewTicker(k.cfg.MetricsInterval)
			defer ticker.Stop()
			for {
				if q, u, ok := readLoad(ctx, b.MetricsURL); ok {
					k.Lock()
					k.load[name] = kvLoad{queue: q, usage: u, expires: time.Now().Add(3 * k.cfg.MetricsInterval)}
					k.Unlock()
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
}

// pressure runs under the router lock.
func (k *kvRouter) pressure(name, endpoint string) (float64, float64) {
	local := float64(k.active[name])
	if endpoint == "" {
		return local, 0
	}
	m := k.load[name]
	if time.Now().After(m.expires) {
		return local, 0.5
	}
	return max(local, m.queue), m.usage
}

// Keep only the three newest starts per replica. Clearing the exact
// reservation on release also handles simultaneous starts and late finishes.
// All reads and updates run under the same lock as candidate selection.
type kvStarts [3]*time.Time

func (k *kvRouter) admit(name string, started *time.Time) {
	k.active[name]++
	*started = time.Now()
	recent := k.recent[name]
	copy(recent[:], recent[1:])
	recent[len(recent)-1] = started
	k.recent[name] = recent
}

func (k *kvRouter) done(name string, started *time.Time) {
	k.active[name]--
	recent := k.recent[name]
	for i, t := range recent {
		if t == started {
			recent[i] = nil
			k.recent[name] = recent
			return
		}
	}
}

func (starts kvStarts) burst(now time.Time) bool {
	for _, t := range starts {
		if t == nil || now.Sub(*t) >= 5*time.Millisecond {
			return false
		}
	}
	return true
}

func (k *kvRouter) loadCost(queue, usage float64) float64 {
	weights := k.cfg.Weights
	return weights.Queue*queue/float64(k.cfg.SpillQueueDepth) + weights.Usage*usage
}

// Reserve one slot for the incoming turn. Only break a warm pin if the
// peer still has lower pressure and weighted load after that reservation.
func (p *Proxy) burstPeer(warm string, options []*router.Backend) *router.Backend {
	k := p.kv
	now := time.Now()
	if !k.recent[warm].burst(now) {
		return nil
	}
	limit := float64(k.cfg.SpillQueueDepth)
	depth, usage := k.pressure(warm, p.config.Backends[warm].MetricsURL)
	best := k.loadCost(depth, usage)
	var peer *router.Backend
	for _, b := range options {
		if _, recovering := k.retryAfter[b.Name]; recovering || k.probing[b.Name] || b.Name == warm || k.recent[b.Name].burst(now) {
			continue
		}
		q, used := k.pressure(b.Name, p.config.Backends[b.Name].MetricsURL)
		projected := q + 1
		if projected >= limit || projected >= depth {
			continue
		}
		cost := k.loadCost(projected, used)
		if cost < best || (cost == best && peer != nil && b.Name < peer.Name) {
			peer, best = b, cost
		}
	}
	return peer
}

// Explicit destinations bypass scoring but still consume replica capacity.
func (k *kvRouter) trackExplicit(name string) func() {
	var started time.Time
	k.Lock()
	k.admit(name, &started)
	k.Unlock()
	return func() {
		k.Lock()
		k.done(name, &started)
		k.Unlock()
	}
}

func readLoad(ctx context.Context, endpoint string) (float64, float64, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, 0, false
	}
	resp, err := kvHTTP.Do(req)
	if err != nil {
		return 0, 0, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return 0, 0, false
	}
	q, u := -1.0, -1.0
	scan := bufio.NewScanner(io.LimitReader(resp.Body, 4<<20))
	for scan.Scan() {
		line := scan.Text()
		key, _, _ := strings.Cut(line, "{")
		key, _, _ = strings.Cut(key, " ")
		if key != "vllm:num_requests_waiting" && key != "vllm:kv_cache_usage_perc" {
			continue
		}
		if i := strings.LastIndexByte(line, '}'); i >= 0 {
			line = line[i+1:]
		} else {
			line = strings.TrimPrefix(line, key)
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil || math.IsInf(v, 0) || math.IsNaN(v) || v < 0 {
			continue
		}
		if key == "vllm:num_requests_waiting" {
			q = max(q, v)
		} else if v <= 1 {
			u = max(u, v)
		}
	}
	return q, u, scan.Err() == nil && q >= 0 && u >= 0
}
