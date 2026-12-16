package metrics

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/telemetry"
)

const broadcastMeterName = "github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/broadcast"

// Failover reasons of the broadcast router.
const (
	FailoverReasonCircuitOpen   = "circuit_open"
	FailoverReasonPrimaryFailed = "primary_failed"
)

// Arcade events stream reconnect reasons.
const (
	ReconnectReasonError  = "error"
	ReconnectReasonClosed = "closed"
)

var (
	broadcastInitOnce sync.Once

	broadcastDuration  metric.Float64Histogram
	broadcastFailovers metric.Int64Counter
	eventsReconnects   metric.Int64Counter
)

func ensureBroadcastInstruments() {
	broadcastInitOnce.Do(func() {
		meter := telemetry.MeterProvider().Meter(broadcastMeterName)
		broadcastDuration, _ = meter.Float64Histogram("wallet.broadcast.duration_seconds",
			metric.WithUnit("s"),
			metric.WithDescription("Duration of each broadcast attempt by service and outcome"),
			metric.WithExplicitBucketBoundaries(0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60))
		broadcastFailovers, _ = meter.Int64Counter("wallet.broadcast.failovers_total",
			metric.WithDescription("Broadcasts routed away from the primary broadcaster, by reason (circuit_open, primary_failed)"))
		eventsReconnects, _ = meter.Int64Counter("wallet.arcade.events_reconnects_total",
			metric.WithDescription("Reconnects of the Arcade status events stream, by reason (error, closed)"))
	})
}

// InitBroadcastCounters exports the failover counter at zero for every reason,
// so an alert can tell "no failovers" from a missing series.
func InitBroadcastCounters(ctx context.Context) {
	ensureBroadcastInstruments()
	if broadcastFailovers != nil {
		for _, reason := range []string{FailoverReasonCircuitOpen, FailoverReasonPrimaryFailed} {
			broadcastFailovers.Add(ctx, 0, metric.WithAttributes(attribute.String("reason", reason)))
		}
	}
}

// RecordBroadcastAttempt records the duration and outcome of one broadcast attempt to the service.
func RecordBroadcastAttempt(ctx context.Context, service, outcome string, duration time.Duration) {
	ensureBroadcastInstruments()
	if broadcastDuration != nil {
		broadcastDuration.Record(ctx, duration.Seconds(), metric.WithAttributes(
			attribute.String("service", service),
			attribute.String("outcome", outcome),
		))
	}
}

// RecordBroadcastFailover counts one broadcast routed away from the primary broadcaster.
func RecordBroadcastFailover(ctx context.Context, reason string) {
	ensureBroadcastInstruments()
	if broadcastFailovers != nil {
		broadcastFailovers.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", reason)))
	}
}

// RegisterCircuitStateGauge registers the circuit breaker state gauge of the service
// (0 closed, 1 open, 2 half-open) backed by state. It returns an unregister func.
func RegisterCircuitStateGauge(service string, state func() int64) (func(), error) {
	meter := telemetry.MeterProvider().Meter(broadcastMeterName)

	gauge, err := meter.Int64ObservableGauge("wallet.broadcast.circuit_state",
		metric.WithDescription("Circuit breaker state of the primary broadcaster: 0 closed, 1 open, 2 half-open"))
	if err != nil {
		return nil, fmt.Errorf("failed to create broadcast.circuit_state gauge: %w", err)
	}

	attrs := metric.WithAttributes(attribute.String("service", service))
	registration, err := meter.RegisterCallback(func(_ context.Context, observer metric.Observer) error {
		observer.ObserveInt64(gauge, state(), attrs)
		return nil
	}, gauge)
	if err != nil {
		return nil, fmt.Errorf("failed to register circuit state gauge callback: %w", err)
	}

	return func() { _ = registration.Unregister() }, nil
}

// InitArcadeEventsCounters exports the events stream reconnect counter at zero for every reason.
func InitArcadeEventsCounters(ctx context.Context) {
	ensureBroadcastInstruments()
	if eventsReconnects != nil {
		for _, reason := range []string{ReconnectReasonError, ReconnectReasonClosed} {
			eventsReconnects.Add(ctx, 0, metric.WithAttributes(attribute.String("reason", reason)))
		}
	}
}

// RecordArcadeEventsReconnect counts one reconnect of the Arcade status events stream.
func RecordArcadeEventsReconnect(ctx context.Context, reason string) {
	ensureBroadcastInstruments()
	if eventsReconnects != nil {
		eventsReconnects.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", reason)))
	}
}
