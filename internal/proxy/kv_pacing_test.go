//go:build kv_diagnostics

package proxy

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestLabPacingFIFO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p labPacer
		start := time.Now()
		var traces [7]kvLabTrace
		for i := range traces {
			go func() {
				if err := p.wait(context.Background(), start, &traces[i]); err != nil {
					t.Error(err)
				}
			}()
			synctest.Wait()
		}
		time.Sleep(6 * time.Millisecond)
		synctest.Wait()
		for i, want := range []int64{0, 0, 0, 0, 2000, 3500, 3500} {
			tr := traces[i]
			if i == 5 && (tr.PaceHead != 2000 || tr.PaceArm != 2000 || tr.PaceWake != 3500) {
				t.Fatalf("FIFO handoff and timer not separated: %+v", tr)
			}
			if i == 6 && (tr.PaceHead != 3500 || tr.PaceWake != 0) {
				t.Fatalf("expired target started another timer: %+v", tr)
			}
			if tr.PaceActive != int64(min(i, 4)) || (i < 4 && tr.PaceWake != 0) {
				t.Fatalf("turn %d: queued requests counted as active or sparse turn timed: %+v", i, tr)
			}
			if tr.PaceEntry != 0 || tr.PaceTarget != want || tr.PaceRelease != want || tr.PaceOrder != i+1 {
				t.Fatalf("turn %d: %+v", i, tr)
			}
		}
	})
}

func TestLabPacingCancellation(t *testing.T) {
	for _, cancelIndex := range []int{0, 1} {
		synctest.Test(t, func(t *testing.T) {
			var p labPacer
			start := time.Now()
			for range 4 {
				if err := p.wait(t.Context(), start, &kvLabTrace{}); err != nil {
					t.Fatal(err)
				}
			}
			var turns [3]kvLabTrace
			var errs [3]error
			ctx, cancel := context.WithCancel(t.Context())
			for i := range turns {
				c := t.Context()
				if i == cancelIndex {
					c = ctx
				}
				go func() { errs[i] = p.wait(c, start, &turns[i]) }()
				synctest.Wait()
			}
			time.Sleep(time.Millisecond)
			cancel()
			synctest.Wait()
			if !errors.Is(errs[cancelIndex], context.Canceled) {
				t.Fatal("cancellation ignored")
			}
			time.Sleep(5 * time.Millisecond)
			synctest.Wait()
			if p.active.Load() != 6 || turns[cancelIndex].PaceOrder != 0 || turns[1-cancelIndex].PaceRelease != 2000 || turns[2].PaceRelease != 3500 {
				t.Fatalf("canceled reservation consumed a slot: %+v", turns)
			}
		})
	}
}

func TestLabPacingScope(t *testing.T) {
	p := burstProxy(t)
	a, _ := p.router.GetBackend("a")
	b, _ := p.router.GetBackend("b")
	route := &kvRoute{k: p.kv, backend: a}
	clock := func(r *kvRoute, id string) *labPacer {
		var tr kvLabTrace
		tr.begin()
		tr.decided(r, id)
		return tr.pacer
	}
	t.Setenv("ELIDA_LAB_PACING", "")
	if clock(route, "alice:lab-1") != nil {
		t.Fatal("pacing enabled by default")
	}
	t.Setenv("ELIDA_LAB_PACING", "1")
	if clock(nil, "alice:lab-1") != nil || clock(route, "alice:probe") != nil {
		t.Fatal("paced explicit or probe")
	}
	pace := clock(route, "alice:lab-1")
	if pace == nil || pace != clock(route, "alice:lab-2") {
		t.Fatal("expected shared queue per replica")
	}
	route.backend = b
	if clock(route, "alice:lab-1") == pace {
		t.Fatal("replicas shared a queue")
	}
}

func TestLabPacingFirstAttemptOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obs := &kvObservation{start: time.Now()}
		obs.lab.pacer = new(labPacer)
		ctx := context.WithValue(t.Context(), kvObservationKey{}, obs)
		req, _ := http.NewRequestWithContext(ctx, "POST", "http://localhost", nil)
		for range 2 {
			if err := kvLabDispatch(req); err != nil {
				t.Fatal(err)
			}
		}
		if obs.lab.Attempts != 2 || obs.lab.PaceOrder != 1 || time.Since(obs.start) != 0 {
			t.Fatal("fallback consumed another slot")
		}
	})
}

func TestLabPacingSparse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p labPacer
		start := time.Now()
		for range 2 {
			if err := p.wait(t.Context(), start, &kvLabTrace{}); err != nil {
				t.Fatal(err)
			}
		}
		for i, step := range []time.Duration{0, 4 * time.Millisecond, time.Millisecond, 0} {
			time.Sleep(step)
			var tr kvLabTrace
			if err := p.wait(t.Context(), start, &tr); err != nil {
				t.Fatal(err)
			}
			if want := []int64{0, 4000, 5000, 7000}[i]; tr.PaceRelease != want {
				t.Fatalf("release %d at %d, want %d", i, tr.PaceRelease, want)
			}
		}
	})
}

func TestLabPacingCompletionsClearPressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p labPacer
		start := time.Now()
		for range 6 {
			tr := kvLabTrace{pacer: &p}
			if err := p.wait(t.Context(), start, &tr); err != nil {
				t.Fatal(err)
			}
			tr.finish(start, "probe", "a", "load")
			if tr.PaceRelease != 0 {
				t.Fatalf("completed requests triggered a delay: %d", tr.PaceRelease)
			}
		}
	})
}
