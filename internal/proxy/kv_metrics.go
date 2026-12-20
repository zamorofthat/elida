package proxy

import (
	"bufio"
	"context"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type kvLoad struct {
	next, expires time.Time
	queue, usage  float64
	pending       bool
}

var kvHTTP = &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// pressure runs under the router lock. Scrapes run outside the request path.
func (k *kvRouter) pressure(name, endpoint string) (float64, float64) {
	local := float64(k.active[name])
	if endpoint == "" {
		return local, 0
	}
	m := k.load[name]
	now := time.Now()
	if !m.pending && now.After(m.next) {
		m.pending = true
		k.load[name] = m
		go func() {
			q, u, ok := readLoad(endpoint)
			k.Lock()
			defer k.Unlock()
			sample := k.load[name]
			sample.pending = false
			sample.next = time.Now().Add(k.cfg.MetricsInterval)
			if ok {
				sample.queue = q
				sample.usage = u
				sample.expires = time.Now().Add(3 * k.cfg.MetricsInterval)
			}
			k.load[name] = sample
		}()
	}
	if now.After(m.expires) {
		return local, 0.5
	}
	return max(local, m.queue), m.usage
}

func readLoad(endpoint string) (float64, float64, bool) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, endpoint, nil)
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
