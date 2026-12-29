package proxy

import (
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	"elida/internal/config"
	"elida/internal/router"
	"elida/internal/session"
)

// Sessions have one pin (empty replica). A shared prefix may be warm on
// several replicas. Each copy consumes one entry in the same bounded LRU.
type kvKey struct {
	digest  [32]byte
	replica string
}

type kvHint struct {
	generation uint64
	key        kvKey
	backend    string
	expires    time.Time
	epoch      uint64
}
type kvRouter struct {
	lab         labPacers
	generation  uint64
	eventCounts map[string]map[string]uint64
	retryAfter  map[string]time.Time
	probing     map[string]bool
	tokenizer   *http.Client
	stop        func()
	stopMetrics func()
	discount    map[string]time.Time
	sync.Mutex
	secret [32]byte
	cfg    config.KVConfig
	active map[string]int
	recent map[string]kvStarts
	load   map[string]kvLoad
	epoch  map[string]uint64
	hints  map[kvKey]*list.Element
	lru    list.List
}

func newKV(c config.KVConfig) *kvRouter {
	if c.SpillQueueDepth == 0 {
		c.SpillQueueDepth = 16
	}
	if c.TTL == 0 {
		c.TTL = 5 * time.Minute
	}
	if c.MaxEntries == 0 {
		c.MaxEntries = 65536
	}
	if c.MetricsInterval == 0 {
		c.MetricsInterval = time.Second
	}
	if c.Weights == nil {
		c.Weights = &config.KVWeights{Affinity: 1, Queue: 0.6, Usage: 0.2}
	}
	if c.FingerprintMessages == 0 {
		c.FingerprintMessages = 4
	}
	var secret [32]byte
	rand.Read(secret[:])
	if c.Events.StaleAfter == 0 {
		c.Events.StaleAfter = 30 * time.Second
	}
	return &kvRouter{
		tokenizer: tokenizerClient(c.TokenizerSocket, c.TokenizerTimeout), secret: secret, cfg: c,
		retryAfter: map[string]time.Time{}, probing: map[string]bool{}, discount: map[string]time.Time{},
		active: map[string]int{}, recent: map[string]kvStarts{},
		load: map[string]kvLoad{}, epoch: map[string]uint64{}, hints: map[kvKey]*list.Element{},
	}
}
func (k *kvRouter) lookup(key kvKey) kvHint {
	if e := k.hints[key]; e != nil {
		h, _ := e.Value.(kvHint)
		if time.Now().Before(h.expires) && k.epoch[h.backend] == h.epoch {
			k.lru.MoveToFront(e)
			return h
		}
		k.lru.Remove(e)
		delete(k.hints, key)
	}
	return kvHint{}
}
func (k *kvRouter) remember(key kvKey, name string, generation uint64) {
	if e := k.hints[key]; e != nil {
		// Completions can arrive in reverse order, including after a spill.
		h, _ := e.Value.(kvHint)
		if h.generation > generation {
			return
		}
		// Most turns refresh the same session and prefix entries.
		h.generation, h.backend, h.epoch = generation, name, k.epoch[name]
		h.expires = time.Now().Add(k.cfg.TTL)
		e.Value = h
		k.lru.MoveToFront(e)
		return
	}
	k.hints[key] = k.lru.PushFront(kvHint{generation, key, name, time.Now().Add(k.cfg.TTL), k.epoch[name]})
	if k.lru.Len() > k.cfg.MaxEntries {
		e := k.lru.Back()
		old, _ := e.Value.(kvHint)
		delete(k.hints, old.key)
		k.lru.Remove(e)
	}
}

type kvRoute struct {
	generation uint64
	started    time.Time
	probe      bool
	released   bool
	k          *kvRouter
	backend    *router.Backend
	prefix     [][32]byte
	key        kvKey
	reason     string
	denial     string
	affinity   float64
	epoch      uint64
}

func (p *Proxy) chooseKV(r *http.Request, s *session.Session, base *router.Backend, body []byte, model, domain string) *kvRoute {
	group := p.config.Backends[base.Name].KVGroup
	if group == "" || r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("X-Backend") != "" {
		return nil
	}
	if model == "" || !router.ModelMatches(base.Models, model) {
		return nil
	}
	guard, _ := r.Context().Value(termsKey{}).(*termsGuard)
	backends := p.router.Backends()
	options := make([]*router.Backend, 0, len(backends))
	var baseDenial string
	var restrictedPeers []string
	for name, b := range backends {
		if p.config.Backends[name].KVGroup != group || b.Type != base.Type || !router.ModelMatches(b.Models, model) {
			continue
		}
		if b.ContextWindow > 0 && s.EstimatePromptTokens(int64(len(body))) > int64(b.ContextWindow) {
			continue
		}
		if p.failover != nil {
			if info, ok := p.failover.GetBackend(name); ok && !info.Healthy {
				continue
			}
		}
		// A replica is still a distinct destination under an enforced agreement.
		// A read grant can also disqualify the original, still-warm backend.
		if guard != nil && guard.enforce && (b != base || guard.dlp != nil) {
			if reason := guard.destination(p, s, b, body); reason != "" {
				if b == base {
					baseDenial = reason
				} else if reason == sensitiveDestinationDenied && guard.destinationTerms(p, s, b, body) == "" {
					// Only an otherwise eligible peer can make DLP the cause of a failed route.
					restrictedPeers = append(restrictedPeers, name)
				}
				continue
			}
		}
		options = append(options, b)
	}
	k := p.kv
	key := kvKey{digest: sha256.Sum256([]byte(fmt.Sprintf("%q/%q/%q/%q/%d", domain, group, model, s.ID, s.StartTime.UnixNano())))}
	k.Lock()
	k.generation++
	route := &kvRoute{k: k, key: key, reason: "load", generation: k.generation}
	// A hint for an excluded replica must not hide a usable shorter match.
	sessionHint := func() string {
		name := k.lookup(key).backend
		if name != "" && !k.unavailableLocked(name) && slices.Contains(options, backends[name]) {
			return name
		}
		return ""
	}
	sessionHints := len(k.cfg.Levels) == 0 || slices.Contains(k.cfg.Levels, "session")
	warm := ""
	if sessionHints {
		warm = sessionHint()
	}
	tokens, prefix := slices.Contains(k.cfg.Levels, "tokens"), slices.Contains(k.cfg.Levels, "prefix")
	computePrefixes := func() {
		if tokens {
			route.prefix = k.tokenPrefixes(r.Context(), domain, group, model, body)
		}
		if len(route.prefix) == 0 && prefix {
			route.prefix = k.prefixes(domain, group, model, body)
		}
	}
	// Stable warm turns need neither prompt decoding nor a tokenizer call.
	skippedPrefixes := warm != "" && (tokens || prefix)
	if warm == "" && (tokens || prefix) {
		k.Unlock()
		computePrefixes()
		k.Lock()
		// A concurrent turn may have completed during the lookup.
		if sessionHints {
			warm = sessionHint()
		}
	}
	kind := "session"
	var matches map[string]kvMatch
	if warm == "" && len(route.prefix) > 0 {
		kind = "prefix"
		matches = k.matchPrefixes(route.prefix, options)
	}
	weights := k.cfg.Weights
	best := math.Inf(-1)
	var newest uint64
	// When only one copy is warm, let ordinary load scoring seed an idle
	// peer instead of sending every overlapping new session to that copy.
	idlePeer := len(matches) == 1 && weights.Queue > 0 && slices.ContainsFunc(options, func(b *router.Backend) bool {
		if matches[b.Name].strength > 0 || k.unavailableLocked(b.Name) {
			return false
		}
		q, _ := k.pressure(b.Name, p.config.Backends[b.Name].MetricsURL)
		return q == 0
	})
	overloaded := false
	for _, b := range options {
		_, recovering := k.retryAfter[b.Name]
		if recovering && k.unavailableLocked(b.Name) {
			continue
		}
		queue, used := k.pressure(b.Name, p.config.Backends[b.Name].MetricsURL)
		affinity := 0.0
		match := matches[b.Name]
		if b.Name == warm {
			match.strength = 1
		}
		if match.strength > 0 {
			if queue >= float64(k.cfg.SpillQueueDepth) {
				overloaded = true
			} else if !idlePeer || queue == 0 {
				affinity = match.strength * k.confidence(b.Name)
			}
		}
		score := weights.Affinity*affinity - k.loadCost(queue, used)
		// Allow one cold turn to test recovery after cooldown, without
		// displacing a healthy warm session or sending a synthetic prompt.
		if recovering && warm == "" && len(matches) == 0 && queue < float64(k.cfg.SpillQueueDepth) {
			score += 1
		}
		// Equal warm scores favor the latest successful placement. A cold
		// tie still uses the backend name, independent of map iteration.
		if affinity == 0 || weights.Affinity == 0 {
			match.generation = 0
		}
		if score > best || (score == best && (match.generation > newest ||
			(match.generation == newest && route.backend != nil && b.Name < route.backend.Name))) {
			newest = match.generation
			route.probe = recovering
			best = score
			route.backend = b
			route.affinity = affinity
			route.epoch = k.epoch[b.Name]
		}
	}
	if route.backend == nil {
		// A denial explains the failed route only if the replica could
		// otherwise serve this turn. Check cooldowns under the scoring lock.
		if baseDenial != "" && !k.unavailableLocked(base.Name) {
			route.denial = baseDenial
		} else if slices.ContainsFunc(restrictedPeers, func(name string) bool { return !k.unavailableLocked(name) }) {
			route.denial = sensitiveDestinationDenied
		}
	} else {
		if route.affinity > 0 {
			route.reason = kind
		} else if overloaded && route.backend.Name != warm && matches[route.backend.Name].strength == 0 {
			route.reason = "spill"
		}
		// A batch of completed decodes can free several slots at once.
		// Session pins would send all their next prefills straight back.
		if route.backend.Name == warm && route.affinity > 0 && (prefix || tokens) && weights.Queue > 0 {
			if peer := p.burstPeer(warm, options); peer != nil {
				route.backend, route.epoch = peer, k.epoch[peer.Name]
				route.reason, route.affinity, route.probe = "spill", 0, false
			}
		}
		if route.probe {
			k.probing[route.backend.Name] = true
		}
		k.admit(route.backend.Name, &route.started)
	}
	k.Unlock()
	// A move gives the new replica a chance to learn this prefix. Only
	// finish publishes the hint, after a successful response in this epoch.
	if skippedPrefixes && route.backend != nil && route.backend.Name != warm {
		computePrefixes()
	}
	return route
}

// Early returns still need to release the reservation without publishing a hint.
func (r *kvRoute) release() {
	r.k.Lock()
	defer r.k.Unlock()
	if !r.released {
		r.releaseLocked()
	}
}

func (r *kvRoute) releaseLocked() {
	r.released = true
	if r.probe {
		delete(r.k.probing, r.backend.Name)
	}
	r.k.done(r.backend.Name, &r.started)
}

// A streaming client may start its next request before the handler returns.
// Publish hints and drop the reservation in one step, exactly once.
func (r *kvRoute) finish(b *router.Backend, status int) {
	k := r.k
	k.Lock()
	defer k.Unlock()
	if r.released {
		return
	}
	r.releaseLocked()
	if r.probe && b == r.backend && status >= 200 && status < 300 && k.epoch[b.Name] == r.epoch {
		delete(k.retryAfter, b.Name)
	}
	if b != r.backend {
		r.reason = "failover"
		r.affinity = 0
	}
	if status >= 200 && status < 300 && b == r.backend && k.epoch[b.Name] == r.epoch {
		for _, key := range r.prefix {
			k.remember(kvKey{digest: key, replica: b.Name}, b.Name, r.generation)
		}
		if len(k.cfg.Levels) == 0 || slices.Contains(k.cfg.Levels, "session") {
			k.remember(r.key, b.Name, r.generation)
		}
	}
}

func (k *kvRouter) confidence(name string) float64 {
	if time.Now().Before(k.discount[name]) {
		return .25
	}
	return 1
}

func (p *Proxy) StopKV() {
	if p.kv != nil && p.kv.stopMetrics != nil {
		p.kv.stopMetrics()
	}
	if p.kv != nil && p.kv.tokenizer != nil {
		p.kv.tokenizer.CloseIdleConnections()
	}
	if p.kv != nil && p.kv.stop != nil {
		p.kv.stop()
	}
}

// Exclude failed replicas even if retrying the current request is disabled.
// The next eligible cold turn after cooldown is the single recovery probe.
func (k *kvRouter) failed(name string) {
	k.Lock()
	defer k.Unlock()
	k.epoch[name]++
	k.retryAfter[name] = time.Now().Add(10 * time.Second)
}
func (k *kvRouter) unavailable(name string) bool {
	k.Lock()
	defer k.Unlock()
	return k.unavailableLocked(name)
}

func (k *kvRouter) unavailableLocked(name string) bool {
	return k.probing[name] || time.Now().Before(k.retryAfter[name])
}

func (p *Proxy) replicaRoundTrip(b *router.Backend, req *http.Request) (*http.Response, error) {
	resp, err := roundTripWithin(b.Transport, req)
	if p.kv != nil && p.config.Backends[b.Name].KVGroup != "" && req.Context().Err() == nil && (err != nil || (resp != nil && resp.StatusCode >= 500)) {
		p.kv.failed(b.Name)
	}
	return resp, err
}

// KVEventCounts exposes only accepted event counts, never hashes or token IDs.
func (p *Proxy) KVEventCounts() map[string]map[string]uint64 {
	k := p.kv
	if k == nil {
		return nil
	}
	k.Lock()
	defer k.Unlock()
	if len(k.eventCounts) == 0 {
		return nil
	}
	out := make(map[string]map[string]uint64, len(k.eventCounts))
	for backend, counts := range k.eventCounts {
		out[backend] = maps.Clone(counts)
	}
	return out
}
