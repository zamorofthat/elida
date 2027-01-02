package session

import (
	"errors"
	"log/slog"
	"maps"
	"slices"
)

// Copy-backed stores apply the callback to the current instance atomically.
// The callback may run repeatedly on contention. A nil result skips the write.
type dataPutter interface {
	update(string, func(*sessionData) *sessionData) error
}

// Only advance the local baseline after the store commits. Periodic and
// end-of-request saves of the same copy must never count a delta twice.
func saveCopy(store dataPutter, s *Session, request bool) {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	local := sessionToData(s)
	err := store.update(local.ID, func(cur *sessionData) *sessionData {
		if cur == nil || !cur.StartTime.Equal(local.StartTime) {
			if request || s.saved != nil {
				return nil
			}
			return local
		}
		out := *local
		// Agreements bind once per session lifetime, including across stale saves.
		if cur.Agreement != nil {
			out.Agreement = cur.Agreement
		}
		if request {
			out.State, out.EndTime, out.Terminated = cur.State, cur.EndTime, cur.Terminated
			out.ResumeCount = cur.ResumeCount
			// A request loaded before client attribution must not erase it.
			if client := cur.Metadata["client"]; client != "" {
				if out.Metadata == nil {
					out.Metadata = make(map[string]string)
				}
				out.Metadata["client"] = client
			}
			out.KillBlockMode, out.KillBlockDuration = cur.KillBlockMode, cur.KillBlockDuration
		}
		// A stale request cannot undo a lifetime restriction.
		for _, key := range []string{sessionOnlyKey, "resumed"} {
			if cur.Metadata[key] == "true" {
				if out.Metadata == nil {
					out.Metadata = map[string]string{}
				}
				out.Metadata[key] = "true"
			}
		}
		if prev := s.saved; prev != nil {
			if request && s.webSocketRequest {
				// Long-lived sockets own their activity and counters. Preserve
				// HTTP routing, tool history and policy decisions from Redis.
				out = *cur
			}
			out.IsWebSocket = local.IsWebSocket || cur.IsWebSocket
			out.FrameCount = cur.FrameCount + (local.FrameCount - prev.FrameCount)
			out.BinaryFrames = cur.BinaryFrames + (local.BinaryFrames - prev.BinaryFrames)
			out.TextFrames = cur.TextFrames + (local.TextFrames - prev.TextFrames)
			out.TokensIn = cur.TokensIn + (local.TokensIn - prev.TokensIn)
			out.TokensOut = cur.TokensOut + (local.TokensOut - prev.TokensOut)
			out.TokensCached = cur.TokensCached + (local.TokensCached - prev.TokensCached)
			out.BytesIn = cur.BytesIn + (local.BytesIn - prev.BytesIn)
			out.BytesOut = cur.BytesOut + (local.BytesOut - prev.BytesOut)
			out.RequestCount = cur.RequestCount + (local.RequestCount - prev.RequestCount)
			out.LastActivity = cur.LastActivity
			if local.LastActivity.After(cur.LastActivity) {
				out.LastActivity = local.LastActivity
			}
			out.CacheByBackend = mergeCache(cur.CacheByBackend, prev.CacheByBackend, local.CacheByBackend)
		}
		return &out
	})
	if err != nil {
		slog.Error("session save failed", "session_id", local.ID, "error", err)
		return
	}
	s.saved = accountingBaseline(local)
}

func accountingBaseline(d *sessionData) *sessionData {
	return &sessionData{ResumeCount: d.ResumeCount, TokensIn: d.TokensIn, TokensOut: d.TokensOut, TokensCached: d.TokensCached,
		FrameCount: d.FrameCount, BinaryFrames: d.BinaryFrames, TextFrames: d.TextFrames,
		BytesIn: d.BytesIn, BytesOut: d.BytesOut, RequestCount: d.RequestCount, CacheByBackend: d.CacheByBackend}
}

func mergeCache(current, base, local map[string]CacheStats) map[string]CacheStats {
	out := maps.Clone(current)
	if len(local) > 0 && out == nil {
		out = make(map[string]CacheStats)
	}
	for name, c := range local {
		prev, total := base[name], out[name]
		total.Responses += c.Responses - prev.Responses
		total.ReportedResponses += c.ReportedResponses - prev.ReportedResponses
		total.ReportedPromptTokens += c.ReportedPromptTokens - prev.ReportedPromptTokens
		if c.CachedPromptTokens != nil {
			n := *c.CachedPromptTokens
			if prev.CachedPromptTokens != nil {
				n -= *prev.CachedPromptTokens
			}
			if total.CachedPromptTokens != nil {
				n += *total.CachedPromptTokens
			}
			total.CachedPromptTokens = &n
		}
		// Routes can wrap between two saves. Count the dropped entries too.
		added := c.Dropped - prev.Dropped + int64(len(c.Routes)-len(prev.Routes))
		if added > 0 {
			keep := min(added, int64(len(c.Routes)))
			routes := append(slices.Clone(total.Routes), c.Routes[int64(len(c.Routes))-keep:]...)
			trim := max(0, len(routes)-maxCacheRoutes)
			total.Dropped += added - keep + int64(trim)
			total.Routes = routes[trim:]
		}
		out[name] = total
	}
	return out
}

const sessionOnlyKey = "cache_session_only"

// RequireSessionCache makes escalation visible before forwarding. A missing
// instance or failed store check must never authorize a wider cache domain.
func (m *Manager) RequireSessionCache(s *Session, escalate bool) (bool, error) {
	store, ok := m.store.(dataPutter)
	if !ok {
		return s.RequireSessionCache(escalate), nil
	}
	required := s.RequireSessionCache(escalate)
	found := false
	err := store.update(s.ID, func(cur *sessionData) *sessionData {
		found = cur != nil && cur.StartTime.Equal(s.StartTime)
		if !found {
			return nil
		}
		if cur.Metadata[sessionOnlyKey] == "true" {
			required = true
			return nil
		}
		if !required {
			return nil
		}
		if cur.Metadata == nil {
			cur.Metadata = map[string]string{}
		}
		cur.Metadata[sessionOnlyKey] = "true"
		return cur
	})
	if err != nil {
		return false, err
	}
	if !found {
		return false, errors.New("cache policy session unavailable")
	}
	return s.RequireSessionCache(required), nil
}

// Two requests can both observe a missing ID. Only the first may create
// the instance. The other must use the same start time and accounting.
func (m *Manager) createSession(id, backend, addr, client string) (*Session, error) {
	candidate := NewSession(id, backend, addr)
	if client != "" {
		candidate.SetMetadata("client", client)
	}
	if store, ok := m.store.(dataPutter); ok {
		data := sessionToData(candidate)
		created := false
		err := store.update(id, func(cur *sessionData) *sessionData {
			created = cur == nil || cur.State == Completed || cur.State == TimedOut
			if !created {
				return nil
			}
			return data
		})
		if err != nil {
			return nil, storeError(id, err)
		}
		if created {
			// The first request must listen to the same Redis kill signal
			// as subsequent requests, even before the first store.Get.
			if rs, ok := store.(*RedisStore); ok {
				candidate = rs.sessionFromData(data)
			} else {
				candidate.saved = accountingBaseline(data)
			}
			m.live.Load().publish(id, LiveEvent{Type: "session_started"})
			return candidate, nil
		}
		current, err := m.Lookup(id)
		if current != nil && current.touchIfActive() {
			return current, nil
		}
		return nil, err
	}
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if cur, ok := m.store.Get(id); ok {
		if cur.touchIfActive() {
			return cur, nil
		}
		if cur.GetState() == Killed {
			return nil, nil
		}
	}
	m.live.Load().publish(id, LiveEvent{Type: "session_started"})
	if m.agentRuns != nil {
		m.agentRuns.created(candidate, client)
	}
	m.store.Put(candidate)
	return candidate, nil
}
