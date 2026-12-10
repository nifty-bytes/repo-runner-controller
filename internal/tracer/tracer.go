// Package tracer sets up OpenTelemetry tracing and metrics, exported over OTLP/HTTP.
//
// The OTLP endpoint and headers come from the standard environment variables, for
// example OTEL_EXPORTER_OTLP_ENDPOINT=http://signoz-otel-collector.signoz:4318.
// When telemetry is disabled the global no-op providers stay in place, so all
// instrumentation in the code base keeps working at no cost.
package tracer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// deltaTemporality sends counters and histograms as deltas (up-down counters and
// gauges stay cumulative), the OTel "delta" preference. SigNoz computes increases of
// cumulative counters from consecutive points, so the first point of a new series is
// lost: an app's first deploy after a restart never showed up. Deltas count every
// increment. OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE overrides this.
func deltaTemporality(k sdkmetric.InstrumentKind) metricdata.Temporality {
	switch k {
	case sdkmetric.InstrumentKindCounter, sdkmetric.InstrumentKindHistogram,
		sdkmetric.InstrumentKindObservableCounter:
		return metricdata.DeltaTemporality
	default:
		return metricdata.CumulativeTemporality
	}
}

// Name is the instrumentation scope used for all spans and instruments.
const Name = "github.com/nifty-bytes/repo-runner-controller"

// Setup installs the global tracer and meter providers. The returned function
// flushes and stops them; it is safe to call when telemetry is disabled.
func Setup(ctx context.Context, enabled bool, serviceName, version string) (func(context.Context) error, error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))
	if !enabled {
		return func(context.Context) error { return nil }, nil
	}

	res, err := resource.Merge(resource.Default(), resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.ServiceName(serviceName),
		semconv.ServiceVersion(version),
	))
	if err != nil {
		return nil, fmt.Errorf("telemetry resource: %w", err)
	}

	traceExp, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("otlp trace exporter: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(traceExp),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)

	var metricOpts []otlpmetrichttp.Option
	if os.Getenv("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE") == "" {
		metricOpts = append(metricOpts, otlpmetrichttp.WithTemporalitySelector(deltaTemporality))
	}
	metricExp, err := otlpmetrichttp.New(ctx, metricOpts...)
	if err != nil {
		return nil, fmt.Errorf("otlp metric exporter: %w", err)
	}
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExp, sdkmetric.WithInterval(30*time.Second))),
		sdkmetric.WithResource(res),
	)
	otel.SetMeterProvider(mp)

	return func(ctx context.Context) error {
		return errors.Join(tp.Shutdown(ctx), mp.Shutdown(ctx))
	}, nil
}
