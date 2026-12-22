//go:build kv_diagnostics

package proxy

import (
	"container/list"
	"context"
	"sync"
	"time"
)

const (
	labGap       = 2 * time.Millisecond
	labWaitLimit = 3500 * time.Microsecond
	labMinActive = 4
	labWindow    = 5 * time.Millisecond
)

// One queue per configured replica in this gateway. No routing state is
// held during the wait. Only the head has a timer, and a canceled turn
// never advances the clock for its successors.
type labPacers struct{ byReplica sync.Map }

func (q *labPacers) forReplica(name string) *labPacer {
	p, _ := q.byReplica.LoadOrStore(name, new(labPacer))
	pacer, ok := p.(*labPacer)
	if !ok {
		panic("kv diagnostics: invalid replica pacer")
	}
	return pacer
}

type labPacer struct {
	active                int // released first attempts whose requests have not finished
	mu                    sync.Mutex
	queue                 list.List
	epoch, previous, last time.Time
	order                 int
}

func (p *labPacer) wait(ctx context.Context, start time.Time, tr *kvLabTrace) error {
	entry := time.Now()
	tr.PaceEntry = entry.Sub(start).Microseconds()
	ready := make(chan struct{})
	p.mu.Lock()
	// Sample under the same lock as release and completion. Arrival includes
	// lock contention in both the wait budget and the reported duration.
	snapshot := time.Now()
	if p.epoch.IsZero() {
		p.epoch = entry
	}
	tr.PaceSnapshotNS = snapshot.Sub(p.epoch).Nanoseconds()
	tr.PacePrior, tr.PaceActive = p.order, p.active
	for _, released := range [...]time.Time{p.previous, p.last} {
		if !released.IsZero() && snapshot.Sub(released) < labWindow {
			tr.PaceRecent++
		}
	}
	tr.PaceEligible = tr.PaceActive >= labMinActive && tr.PaceRecent == 2
	item := p.queue.PushBack(ready)
	if p.queue.Front() == item {
		close(ready)
	}
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		head := p.queue.Front() == item
		p.queue.Remove(item)
		if head && p.queue.Len() > 0 {
			next, ok := p.queue.Front().Value.(chan struct{})
			if !ok {
				panic("kv diagnostics: invalid queue entry")
			}
			close(next)
		}
		p.mu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ready:
	}
	tr.PaceHead = time.Since(start).Microseconds()
	// Handoff synchronizes the head with the last release. It can change
	// the spacing target, but never the eligibility sampled at insertion.
	target := entry
	if next := p.last.Add(labGap); tr.PaceEligible && next.After(entry) {
		target = next
	}
	if limit := entry.Add(labWaitLimit); target.After(limit) {
		target = limit
	}
	tr.PaceTarget = target.Sub(start).Microseconds()
	arm := time.Now()
	if remaining := target.Sub(arm); remaining > 0 {
		tr.PaceArm = arm.Sub(start).Microseconds()
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			tr.PaceWake = time.Since(start).Microseconds()
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	p.previous, p.last = p.last, time.Now()
	p.active++
	p.order++
	tr.PaceOrder = p.order
	tr.PaceReleaseNS = p.last.Sub(p.epoch).Nanoseconds()
	tr.PaceRelease = p.last.Sub(start).Microseconds()
	tr.PaceWaitNS = p.last.Sub(entry).Nanoseconds()
	return nil
}
