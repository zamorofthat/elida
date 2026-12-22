//go:build kv_diagnostics

package proxy

import (
	"container/list"
	"context"
	"sync"
	"sync/atomic"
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
	return p.(*labPacer)
}

type labPacer struct {
	active         atomic.Int64 // released first attempts whose requests have not finished
	mu             sync.Mutex
	queue          list.List
	previous, last time.Time
	order          int
}

func (p *labPacer) wait(ctx context.Context, start time.Time, tr *kvLabTrace) error {
	entry := time.Now()
	tr.PaceActive = p.active.Load()
	tr.PaceEntry = entry.Sub(start).Microseconds()
	ready := make(chan struct{})
	p.mu.Lock()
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
			close(p.queue.Front().Value.(chan struct{}))
		}
		p.mu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ready:
	}
	tr.PaceHead = time.Since(start).Microseconds()
	// The handoff channel synchronizes release history and order.
	// Two recent releases signal pressure. Sparse pairs pass immediately.
	target := entry
	if next := p.last.Add(labGap); tr.PaceActive >= labMinActive && entry.Sub(p.previous) < labWindow && next.After(entry) {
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
	if err := ctx.Err(); err != nil {
		return err
	}
	p.previous, p.last = p.last, time.Now()
	p.active.Add(1)
	p.order++
	tr.PaceOrder = p.order
	tr.PaceRelease = p.last.Sub(start).Microseconds()
	tr.PaceWaitNS = p.last.Sub(entry).Nanoseconds()
	return nil
}
