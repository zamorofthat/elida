package session

// CacheStats describes usage observed from one serving backend. Only prompts
// with explicit cache counts contribute to the hit ratio's denominator.
type CacheStats struct {
	Responses            int64  `json:"responses"`
	ReportedResponses    int64  `json:"reported_responses"`
	ReportedPromptTokens int64  `json:"reported_prompt_tokens"`
	CachedPromptTokens   *int64 `json:"cached_prompt_tokens"`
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
		s.Metadata["cache_session_only"] = "true"
	}
	return s.Metadata["cache_session_only"] == "true"
}
