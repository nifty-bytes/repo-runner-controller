// Package metrics holds the controller's domain metrics. They are created on the
// global meter provider, so they are no-ops when telemetry is disabled.
package metrics

import (
	"context"
	"slices"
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
	removed    metric.Int64Counter

	mu        sync.Mutex
	runners   int64
	lastOK    int64
	repos     []string
	rateLimit int64 // -1 until GitHub has answered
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
		instance = &Metrics{rateLimit: -1}
		instance.reconciles, _ = m.Int64Counter("rrc.reconciles",
			metric.WithDescription("Runner reconciles by result."))
		instance.duration, _ = m.Float64Histogram("rrc.reconcile.duration",
			metric.WithUnit("s"),
			metric.WithDescription("Time to reconcile repository runners."),
			// A pass takes well under a minute; the SDK defaults are too coarse below 5s.
			metric.WithExplicitBucketBoundaries(0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60))
		instance.removed, _ = m.Int64Counter("rrc.runners.removed",
			metric.WithDescription("RunnerDeployments deleted because their repository no longer qualifies."))
		_, _ = m.Int64ObservableGauge("rrc.runner",
			metric.WithDescription("1 per repository with a managed runner after the last successful reconcile."),
			metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
				instance.mu.Lock()
				defer instance.mu.Unlock()
				for _, r := range instance.repos {
					o.Observe(1, metric.WithAttributes(attribute.String("repository", r)))
				}
				return nil
			}))
		_, _ = m.Int64ObservableGauge("rrc.github.rate_limit.remaining",
			metric.WithDescription("GitHub API requests left in the current rate-limit window, from the last response."),
			metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
				instance.mu.Lock()
				defer instance.mu.Unlock()
				if instance.rateLimit >= 0 {
					o.Observe(instance.rateLimit)
				}
				return nil
			}))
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

// RunnerReconcile records a reconcile: the repositories left with a runner and
// how many RunnerDeployments it deleted.
func (m *Metrics) RunnerReconcile(ctx context.Context, seconds float64, repos []string, removed int, err error) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	attrs := metric.WithAttributes(attribute.String("result", result))
	m.reconciles.Add(ctx, 1, attrs)
	m.duration.Record(ctx, seconds, attrs)
	if removed > 0 {
		m.removed.Add(ctx, int64(removed))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		m.runners = int64(len(repos))
		m.repos = slices.Clone(repos)
		m.lastOK = 1
	} else {
		m.lastOK = 0
	}
}

// GitHubRateLimit records the X-RateLimit-Remaining value of a GitHub response.
func (m *Metrics) GitHubRateLimit(remaining int64) {
	m.mu.Lock()
	m.rateLimit = remaining
	m.mu.Unlock()
}
