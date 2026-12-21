package session

// CacheStats describes usage observed from one serving backend. Only prompts
// with explicit cache counts contribute to the hit ratio's denominator.
type CacheStats struct {
	Routes               []CacheRoute `json:"routes,omitempty"`
	Dropped              int64        `json:"routes_dropped,omitempty"`
	Responses            int64        `json:"responses"`
	ReportedResponses    int64        `json:"reported_responses"`
	ReportedPromptTokens int64        `json:"reported_prompt_tokens"`
	CachedPromptTokens   *int64       `json:"cached_prompt_tokens"`
}

// RecordReply updates token totals and coverage together so snapshots cannot
// see a cache count without the corresponding prompt.
func (s *Session) RecordReply(backend string, in, out int64, cached *int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.TokensIn += in
	s.TokensOut += out
	if s.CacheByBackend == nil {
		s.CacheByBackend = make(map[string]CacheStats)
	}
	c := s.CacheByBackend[backend]
	c.Responses++
	if cached != nil && in > 0 && *cached >= 0 && *cached <= in {
		s.TokensCached += *cached
		c.ReportedResponses++
		c.ReportedPromptTokens += in
		total := *cached
		if c.CachedPromptTokens != nil {
			total += *c.CachedPromptTokens
		}
		// Snapshot and Redis copies share immutable counts.
		c.CachedPromptTokens = &total
	}
	s.CacheByBackend[backend] = c
}

// MoveRequest corrects the provisional backend recorded before policy ran.
func (s *Session) MoveRequest(from, to string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.BackendsUsed[from] > 1 {
		s.BackendsUsed[from]--
	} else {
		delete(s.BackendsUsed, from)
	}
	s.BackendsUsed[to]++
	s.Backend = to
}

// RequireSessionCache latches a policy escalation for this session instance.
func (s *Session) RequireSessionCache(escalate bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if escalate {
		s.Metadata[sessionOnlyKey] = "true"
	}
	return s.Metadata[sessionOnlyKey] == "true"
}

// CacheRoute holds content-free observations for one chat request.
type CacheRoute struct {
	Backend            string  `json:"backend_id"`
	Reason             string  `json:"route_reason"`
	Affinity           float64 `json:"affinity_score"`
	Mode               string  `json:"isolation_mode,omitempty"`
	Domain             string  `json:"isolation_domain,omitempty"`
	PromptTokens       int64   `json:"prompt_tokens"`
	CachedPromptTokens *int64  `json:"cached_prompt_tokens"`
	TTFT               *int64  `json:"ttft_ms"`
	Status             int     `json:"status"`
}

const maxCacheRoutes = 64

// RecordCacheRoute keeps a bounded sample per backend. History is immutable
// once published, so concurrent snapshots can share the previous slice.
func (s *Session) RecordCacheRoute(turn CacheRoute) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.CacheByBackend == nil {
		s.CacheByBackend = map[string]CacheStats{}
	}
	c := s.CacheByBackend[turn.Backend]
	const limit = maxCacheRoutes
	if len(c.Routes) >= limit {
		c.Routes = c.Routes[len(c.Routes)-limit+1:]
		c.Dropped++
	}
	c.Routes = append(c.Routes[:len(c.Routes):len(c.Routes)], turn)
	s.CacheByBackend[turn.Backend] = c
}
