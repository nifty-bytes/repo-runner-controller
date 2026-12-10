package tracer

import (
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestDeltaTemporality(t *testing.T) {
	cases := map[sdkmetric.InstrumentKind]metricdata.Temporality{
		sdkmetric.InstrumentKindCounter:         metricdata.DeltaTemporality,
		sdkmetric.InstrumentKindHistogram:       metricdata.DeltaTemporality,
		sdkmetric.InstrumentKindUpDownCounter:   metricdata.CumulativeTemporality,
		sdkmetric.InstrumentKindObservableGauge: metricdata.CumulativeTemporality,
	}
	for k, want := range cases {
		if got := deltaTemporality(k); got != want {
			t.Errorf("%v: got %v, want %v", k, got, want)
		}
	}
}
