// Package metrics holds the controller's domain metrics. They are created on the
// global meter provider, so they are no-ops when telemetry is disabled.
package metrics

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const scope = "github.com/nifty-bytes/repo-runner-controller"

// Metrics are the controller's domain instruments.
type Metrics struct {
	reconciles metric.Int64Counter
	duration   metric.Float64Histogram

	mu      sync.Mutex
	runners int64
	lastOK  int64
}

var (
	instance *Metrics
	once     sync.Once
)

// Get returns the process-wide metrics, creating the instruments on first use.
// Call it after the meter provider is installed.
func Get() *Metrics {
	once.Do(func() {
		m := otel.Meter(scope)
		instance = &Metrics{}
		instance.reconciles, _ = m.Int64Counter("rrc.reconciles",
			metric.WithDescription("Runner reconciles by result."))
		instance.duration, _ = m.Float64Histogram("rrc.reconcile.duration",
			metric.WithUnit("s"),
			metric.WithDescription("Time to reconcile repository runners."))
		_, _ = m.Int64ObservableGauge("rrc.runners",
			metric.WithDescription("Repositories with a managed runner after the last successful reconcile."),
			metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
				instance.mu.Lock()
				defer instance.mu.Unlock()
				o.Observe(instance.runners)
				return nil
			}))
		_, _ = m.Int64ObservableGauge("rrc.reconcile.last_success",
			metric.WithDescription("1 if the last reconcile succeeded, else 0."),
			metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
				instance.mu.Lock()
				defer instance.mu.Unlock()
				o.Observe(instance.lastOK)
				return nil
			}))
	})
	return instance
}

// RunnerReconcile records a reconcile and how many runners it left.
func (m *Metrics) RunnerReconcile(ctx context.Context, seconds float64, runners int, err error) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	attrs := metric.WithAttributes(attribute.String("result", result))
	m.reconciles.Add(ctx, 1, attrs)
	m.duration.Record(ctx, seconds, attrs)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		m.runners = int64(runners)
		m.lastOK = 1
	} else {
		m.lastOK = 0
	}
}
