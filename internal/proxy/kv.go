package proxy

import (
	"container/list"
	"crypto/sha256"
	"fmt"
	"math"
	"net/http"
	"sort"
	"sync"
	"time"

	"elida/internal/config"
	"elida/internal/router"
	"elida/internal/session"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type kvHint struct {
	key     [32]byte
	backend string
	expires time.Time
	epoch   uint64
}
type kvRouter struct {
	sync.Mutex
	cfg    config.KVConfig
	active map[string]int
	load   map[string]kvLoad
	epoch  map[string]uint64
	hints  map[[32]byte]*list.Element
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
	return &kvRouter{cfg: c, active: map[string]int{}, load: map[string]kvLoad{}, epoch: map[string]uint64{}, hints: map[[32]byte]*list.Element{}}
}
func (k *kvRouter) lookup(key [32]byte) string {
	if e := k.hints[key]; e != nil {
		h := e.Value.(kvHint)
		if time.Now().Before(h.expires) && k.epoch[h.backend] == h.epoch {
			k.lru.MoveToFront(e)
			return h.backend
		}
		k.lru.Remove(e)
		delete(k.hints, key)
	}
	return ""
}
func (k *kvRouter) remember(key [32]byte, name string) {
	if e := k.hints[key]; e != nil {
		k.lru.Remove(e)
	}
	k.hints[key] = k.lru.PushFront(kvHint{key, name, time.Now().Add(k.cfg.TTL), k.epoch[name]})
	if k.lru.Len() > k.cfg.MaxEntries {
		e := k.lru.Back()
		delete(k.hints, e.Value.(kvHint).key)
		k.lru.Remove(e)
	}
}

type kvRoute struct {
	k        *kvRouter
	backend  *router.Backend
	key      [32]byte
	reason   string
	affinity float64
	epoch    uint64
}

func (p *Proxy) chooseKV(r *http.Request, s *session.Session, base *router.Backend, body []byte, domain string) *kvRoute {
	group := p.config.Backends[base.Name].KVGroup
	if group == "" || r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("X-Backend") != "" {
		return nil
	}
	model := extractModelFromBody(body)
	if model == "" || !router.ModelMatches(base.Models, model) {
		return nil
	}
	var options []*router.Backend
	for name, b := range p.router.Backends() {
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
		options = append(options, b)
	}
	sort.Slice(options, func(i, j int) bool { return options[i].Name < options[j].Name })
	k := p.kv
	key := sha256.Sum256([]byte(fmt.Sprintf("%q/%q/%q/%q/%d", domain, group, model, s.ID, s.StartTime.UnixNano())))
	route := &kvRoute{k: k, key: key, reason: "load"}
	k.Lock()
	defer k.Unlock()
	warm := k.lookup(key)
	best := math.Inf(-1)
	for _, b := range options {
		queue, used := k.pressure(b.Name, p.config.Backends[b.Name].MetricsURL)
		affinity := 0.0
		if b.Name == warm {
			if queue >= float64(k.cfg.SpillQueueDepth) {
				route.reason = "spill"
			} else {
				affinity = 1
			}
		}
		score := affinity - 0.6*queue/float64(k.cfg.SpillQueueDepth) - 0.2*used
		if score > best {
			best = score
			route.backend = b
			route.affinity = affinity
			route.epoch = k.epoch[b.Name]
		}
	}
	if route.backend != nil {
		if route.affinity > 0 {
			route.reason = "session"
		}
		k.active[route.backend.Name]++
	}
	return route
}
func (r *kvRoute) release() {
	r.k.Lock()
	defer r.k.Unlock()
	r.k.active[r.backend.Name]--
}
func (r *kvRoute) finish(span trace.Span, b *router.Backend, status int) {
	k := r.k
	k.Lock()
	if b != r.backend || status >= 500 {
		k.epoch[r.backend.Name]++
	}
	if b != r.backend {
		r.reason = "failover"
		r.affinity = 0
	}
	if status >= 200 && status < 300 && b == r.backend && k.epoch[b.Name] == r.epoch {
		k.remember(r.key, b.Name)
	}
	k.Unlock()
	span.SetAttributes(attribute.String("elida.backend", b.Name), attribute.String("elida.route_reason", r.reason), attribute.Float64("elida.affinity_score", r.affinity))
}
