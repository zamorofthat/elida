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
	mu             sync.Mutex
	queue          list.List
	previous, last time.Time
	order          int
}

func (p *labPacer) wait(ctx context.Context, start time.Time, tr *kvLabTrace) error {
	entry := time.Now()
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
	// The handoff channel synchronizes release history and order.
	// Two recent releases signal pressure. Sparse pairs pass immediately.
	target := entry
	if next := p.last.Add(labGap); entry.Sub(p.previous) < labWindow && next.After(entry) {
		target = next
	}
	if limit := entry.Add(labWaitLimit); target.After(limit) {
		target = limit
	}
	tr.PaceTarget = target.Sub(start).Microseconds()
	if remaining := time.Until(target); remaining > 0 {
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p.previous, p.last = p.last, time.Now()
	p.order++
	tr.PaceOrder = p.order
	tr.PaceRelease = p.last.Sub(start).Microseconds()
	tr.PaceWaitNS = p.last.Sub(entry).Nanoseconds()
	return nil
}
