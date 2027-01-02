package session

import (
	"testing"
	"time"
)

func TestLiveFeedGap(t *testing.T) {
	f := &LiveFeed{}
	_, wake, _ := f.Next(0)
	for i := range len(f.pages)*livePageSize + 1 {
		f.RiskChanged("session", float64(i))
	}
	select {
	case <-wake:
	default:
		t.Fatal("lost wakeup")
	}
	if _, _, gap := f.Next(0); !gap {
		t.Fatal("overrun silently skipped events")
	}
	if ev, _, gap := f.Next(1); gap || ev.Sequence != 2 {
		t.Fatalf("oldest retained event: %+v", ev)
	}
	f.slot(1).Timestamp = time.Now().Add(-6 * time.Minute)
	if _, _, gap := f.Next(1); !gap {
		t.Fatal("expired event replayed")
	}
}
