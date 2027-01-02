//go:build unix

package toolrunner

import (
	"errors"
	"slices"
	"testing"
	"time"

	"elida/internal/toolauth"
)

// Use the same adapter and database for each pair. The direct call is
// test-only. No inference or network policy time is included.
func BenchmarkReviewedDraft(b *testing.B) {
	samples := map[string][]time.Duration{}
	var f *draftFixture
	for i := 0; i < b.N; i++ {
		if i%512 == 0 {
			f = newDraftFixture(b)
		}
		op := f.propose(b)
		direct := toolauth.NewDraft(f.job, f.node, op.TurnID, op.CallID)
		baseline := func() {
			start := time.Now()
			rec, err := f.db.create(b.Context(), direct, start.Add(2*time.Second))
			samples["direct"] = append(samples["direct"], time.Since(start))
			if err != nil || rec.Outcome != "succeeded" {
				b.Fatal("direct", err)
			}
		}
		if i%2 == 0 {
			baseline()
		}
		start := time.Now()
		_, err := f.writer.Dispatch(b.Context(), op)
		samples["challenge"] = append(samples["challenge"], time.Since(start))
		var pending *PendingReview
		if !errors.As(err, &pending) {
			b.Fatal("missing review", err)
		}
		start = time.Now()
		items := f.queue.List()
		if len(items) != 1 || !f.queue.ReviewAs(items[0].ID, "issuer", "oidc:reviewer", true) {
			b.Fatal("review failed")
		}
		samples["synthetic-review"] = append(samples["synthetic-review"], time.Since(start))
		start = time.Now()
		rec, err := pending.Retry(b.Context())
		samples["dispatch"] = append(samples["dispatch"], time.Since(start))
		if err != nil || rec.Outcome != "succeeded" {
			b.Fatal("reviewed", err)
		}
		if i%2 != 0 {
			baseline()
		}
		samples["overhead"] = append(samples["overhead"], samples["dispatch"][i]-samples["direct"][i])
	}
	b.StopTimer()
	b.ReportMetric(0, "ns/op")
	for label, d := range samples {
		slices.Sort(d)
		b.ReportMetric(float64(d[(len(d)-1)/2])/1e3, label+"-p50-us")
		b.ReportMetric(float64(d[(95*len(d)-1)/100])/1e3, label+"-p95-us")
	}
}
