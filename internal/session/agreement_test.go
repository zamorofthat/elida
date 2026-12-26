package session

import (
	"sync"
	"testing"
	"time"
)

func TestAgreementFirstWriter(t *testing.T) {
	for _, store := range []Store{NewMemoryStore(), NewCopyStore()} {
		m := NewManager(store, time.Hour)
		m.EnableTermsObservation()
		f := m.EnableLive()
		var wg sync.WaitGroup
		ready := make(chan struct{}, 2)
		run := make(chan struct{})
		for _, model := range []string{"a", "b"} {
			wg.Go(func() {
				s := m.GetOrCreate("id", "backend", "addr")
				done := m.TrackRequest(s)
				defer done()
				ready <- struct{}{}
				<-run
				terms := Terms{Model: model, Tools: map[string]string{"read": "hash"}}
				m.ObserveTerms(s, terms, terms)
			})
		}
		<-ready
		<-ready
		close(run)
		wg.Wait()
		_, n := f.Cursor()
		counts := map[string]int{}
		for i := uint64(0); i < n; i++ {
			ev, _, _ := f.Next(i)
			counts[ev.Type]++
		}
		if counts["terms_agreed"] != 1 || counts["out_of_terms_call"] != 1 || counts["session_started"] != 1 {
			t.Fatalf("events %v", counts)
		}
		s, _ := m.Get("id")
		a := s.Snapshot().Agreement
		if a == nil {
			t.Fatal("agreement lost")
		}
		delete(a.Tools, "read")
		if s.Snapshot().Agreement.Tools["read"] != "hash" {
			t.Fatal("snapshot aliases live terms")
		}
		m.Complete("id")
		if m.GetOrCreate("id", "backend", "addr").Snapshot().Agreement != nil {
			t.Fatal("reused ID inherited agreement")
		}
	}
}

func TestAgreementPreflightDoesNotReserveFirstOffer(t *testing.T) {
	m := NewManager(NewMemoryStore(), time.Minute)
	m.EnableTermsObservation()
	f := m.EnableLive()
	s := m.GetOrCreate("chat", "primary", "local")
	_, before := f.Cursor()
	waiting, admitted := Terms{Model: "waiting"}, Terms{Model: "admitted"}
	if events := m.PreflightTerms(s, waiting, waiting); len(events) != 0 || s.AgreementHash() != "" {
		t.Fatalf("preflight committed terms: %+v", events)
	}
	if _, head := f.Cursor(); head != before {
		t.Fatal("preflight published an agreement")
	}
	// While one turn awaits external policy, a different turn is admitted.
	if events := m.CheckTerms(s, admitted, admitted, true); len(events) != 1 || events[0].Type != "terms_agreed" {
		t.Fatalf("first admitted offer: %+v", events)
	}
	if events := m.CheckTerms(s, waiting, waiting, true); len(events) != 1 || events[0].Action != "deny" || events[0].Finding != "model_changed" {
		t.Fatalf("late decision bypassed terms: %+v", events)
	}
}

func TestAgreementNarrowingAndExpansion(t *testing.T) {
	m := NewManager(NewMemoryStore(), time.Minute)
	m.EnableTermsObservation()
	f := m.EnableLive()
	s := m.GetOrCreate("chat", "primary", "local")
	terms := Terms{Model: "demo", MaxOutput: 10, Tools: map[string]string{"read": "schema"}}
	m.ObserveTerms(s, terms, terms)
	_, cursor := f.Cursor()
	m.ObserveTerms(s, Terms{Model: "demo", MaxOutput: 5}, terms)
	if _, head := f.Cursor(); head != cursor {
		t.Fatal("narrower offer caused a finding")
	}
	m.ObserveTerms(s, Terms{Model: "different", MaxOutput: 11, Stream: true}, terms)
	for _, reason := range []string{"model_changed", "streaming_added", "output_limit_exceeded"} {
		ev, _, gap := f.Next(cursor)
		if gap || ev.Finding != reason || ev.Type != "out_of_terms_call" {
			t.Fatalf("expected %s, got %+v", reason, ev)
		}
		cursor = ev.Sequence
	}
}

func TestAgreementConcurrentExpansion(t *testing.T) {
	m := NewManager(NewMemoryStore(), time.Hour)
	m.EnableTermsObservation()
	s := m.GetOrCreate("id", "primary", "local")
	initial := Terms{Model: "original", Tools: map[string]string{"read": "v1"}}
	if events := m.CheckTerms(s, initial, initial, true); len(events) != 1 || events[0].Type != "terms_agreed" {
		t.Fatal(events)
	}
	var wg sync.WaitGroup
	for _, name := range []string{"deploy_prod", "write"} {
		wg.Go(func() {
			next := Terms{Model: "original", Tools: map[string]string{"read": "v1", name: "v1"}}
			events := m.CheckTerms(s, next, next, true)
			if len(events) != 1 || events[0].Action != "deny" || events[0].Finding != "tool_added" {
				t.Errorf("expansion: %+v", events)
			}
		})
	}
	wg.Wait()
	if len(s.Snapshot().Agreement.Tools) != 1 {
		t.Fatal("concurrent expansion changed the agreement")
	}
}

func (s *Session) agentAgreementHash() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.agentAgreementHashLocked()
}

func TestAgentAgreementProvenance(t *testing.T) {
	store := NewMemoryStore()
	m := NewManager(store, time.Hour)
	terms := Terms{Model: "m", Tools: map[string]string{"read": "hash"}}
	s := m.GetOrCreate("s", "backend", "")
	if s.agentAgreementHash() != "" {
		t.Fatal("absent terms")
	}
	m.PreflightTerms(s, terms, terms)
	if s.agentAgreementHash() != "" {
		t.Fatal("preflight created authority")
	}
	m.ObserveTerms(s, terms, terms)
	original := s.AgreementHash()
	m.CheckTerms(s, terms, terms, true)
	if original == "" || s.agentAgreementHash() != "" {
		t.Fatal("audit upgraded to enforce")
	}
	late := m.GetOrCreate("late", "backend", "")
	late.TouchAndRecord(1, "m")
	late.TouchAndRecord(1, "m")
	m.CheckTerms(late, terms, terms, true)
	if late.AgreementHash() == "" || late.agentAgreementHash() != "" {
		t.Fatal("later turn supplied original agreement")
	}
	store.Delete("s")
	fresh := m.GetOrCreate("s", "backend", "")
	m.CheckTerms(fresh, terms, terms, true)
	if fresh.agentAgreementHash() != original {
		t.Fatal("v1 enforcement or hash changed")
	}
	restored := newSessionFromData(sessionToData(fresh), make(chan struct{}))
	if restored.agentAgreementHash() != "" {
		t.Fatal("serialized authority")
	}
	fresh.Agreement.Version++
	if fresh.agentAgreementHash() != "" {
		t.Fatal("unknown version")
	}
	fresh.Agreement.Version--
	m.Kill("s")
	if fresh.agentAgreementHash() != "" {
		t.Fatal("killed")
	}
	if !m.Resume("s") || fresh.agentAgreementHash() != "" {
		t.Fatal("resumed")
	}
}
