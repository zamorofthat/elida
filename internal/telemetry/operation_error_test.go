package telemetry

import (
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestOperationErrorDoesNotAssumePolicyViolation(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(t.Context()) }()
	p := &Provider{meter: mp.Meter("test")}
	p.initMetricInstruments()
	p.RecordOperationDuration(t.Context(), 1, "model", "provider", true)
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name == "gen_ai.client.operation.duration" {
				hist, ok := m.Data.(metricdata.Histogram[float64])
				if !ok || len(hist.DataPoints) != 1 {
					t.Fatalf("unexpected duration data: %v", m.Data)
				}
				point := hist.DataPoints[0]
				v, ok := point.Attributes.Value(attribute.Key("error.type"))
				if !ok || v.AsString() == "policy_violation" {
					t.Errorf("generic failure classified as %v", v)
				}
				return
			}
		}
	}
	t.Fatal("missing duration")
}
