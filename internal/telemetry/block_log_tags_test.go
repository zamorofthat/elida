package telemetry

import (
	"context"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

type recordingLogExporter struct {
	mu      sync.Mutex
	records []sdklog.Record
}

func (r *recordingLogExporter) Export(_ context.Context, recs []sdklog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rec := range recs {
		r.records = append(r.records, rec.Clone())
	}
	return nil
}
func (r *recordingLogExporter) Shutdown(context.Context) error   { return nil }
func (r *recordingLogExporter) ForceFlush(context.Context) error { return nil }

// The block log record carries the rule's framework tags, as the OCSF block
// finding does, so a log-only consumer sees them too.
func TestBlockLogCarriesFrameworkTags(t *testing.T) {
	exp := &recordingLogExporter{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(exp)))
	defer func() { _ = lp.Shutdown(context.Background()) }()
	p := &Provider{logger: lp.Logger("test")}

	p.EmitBlockLog(context.Background(), "s1", "block_dangerous_tools", "rm -rf /", "b", "m",
		[]string{"owasp-llm-2026:LLM03", "mitre-atlas:AML.T0053"})

	exp.mu.Lock()
	defer exp.mu.Unlock()
	if len(exp.records) != 1 {
		t.Fatalf("records = %d, want 1", len(exp.records))
	}
	var got []string
	exp.records[0].WalkAttributes(func(kv attribute.KeyValue) bool {
		if kv.Key == "elida.violation.frameworks" && kv.Value.Type() == attribute.STRINGSLICE {
			got = kv.Value.AsStringSlice()
		}
		return true
	})
	if len(got) != 2 || got[0] != "owasp-llm-2026:LLM03" || got[1] != "mitre-atlas:AML.T0053" {
		t.Fatalf("elida.violation.frameworks = %v", got)
	}
}
