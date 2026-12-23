package services

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/telemetry"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// metricsReader is installed once for the whole test binary: the services
// instruments bind to the telemetry provider on first use. Other tests record
// calls too, so assertions compare before/after deltas.
var metricsReader = sdkmetric.NewManualReader()

func TestMain(m *testing.M) {
	telemetry.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricsReader)))
	os.Exit(m.Run())
}

func TestBroadcastRouterRecordsCallMetrics(t *testing.T) {
	// given: the primary fails on transport and the failover succeeds
	given := newRouterFixture(t, 3)
	given.primary.name = "Arcade-metrics"
	given.primary.responses = []func() (*wdk.PostedTxID, error){transportErrorResponse()}
	given.router.primary = given.primary.target()
	failover := &fakeTarget{name: "ARC-metrics", responses: []func() (*wdk.PostedTxID, error){successResponse()}}
	given.withFailovers(failover)

	callsTotal := func(service, outcome string) int64 {
		return metricPoint(t, "wallet.services.calls_total", attrs("method", postBEEFMethod, "service", service, "outcome", outcome))
	}
	attempts := func(service, outcome string) int64 {
		return metricPoint(t, "wallet.broadcast.duration_seconds", attrs("service", service, "outcome", outcome))
	}
	failovers := func() int64 {
		return metricPoint(t, "wallet.broadcast.failovers_total", attrs("reason", "primary_failed"))
	}
	primaryCallsBefore, failoverCallsBefore := callsTotal("Arcade-metrics", "error"), callsTotal("ARC-metrics", "ok")
	primaryAttemptsBefore, failoverAttemptsBefore := attempts("Arcade-metrics", "transport_error"), attempts("ARC-metrics", "success")
	failoversBefore := failovers()

	// when:
	given.broadcast()

	// then: each attempt is counted under PostBEEF with its own service and outcome
	assert.Equal(t, int64(1), callsTotal("Arcade-metrics", "error")-primaryCallsBefore)
	assert.Equal(t, int64(1), callsTotal("ARC-metrics", "ok")-failoverCallsBefore)

	// and: the duration histogram carries the broadcast-specific outcome
	assert.Equal(t, int64(1), attempts("Arcade-metrics", "transport_error")-primaryAttemptsBefore)
	assert.Equal(t, int64(1), attempts("ARC-metrics", "success")-failoverAttemptsBefore)

	// and: the failover is counted as caused by the primary failing
	assert.Equal(t, int64(1), failovers()-failoversBefore)
}

func TestBroadcastRouterSeparatesRateLimitFromBackpressure(t *testing.T) {
	// given: Arcade answers 429, then 503, then accepts
	given := newRouterFixture(t, 3)
	given.primary.name = "Arcade-rate-limit-metrics"
	given.primary.responses = []func() (*wdk.PostedTxID, error){
		rateLimitedResponse(0), backpressureResponse(0), successResponse(),
	}
	given.router.primary = given.primary.target()

	attempts := func(outcome string) int64 {
		return metricPoint(t, "wallet.broadcast.duration_seconds", attrs("service", "Arcade-rate-limit-metrics", "outcome", outcome))
	}
	rateLimitedBefore, backpressureBefore := attempts("rate_limited"), attempts("backpressure")

	// when:
	given.broadcast()

	// then: each kind of slow-down is counted under its own outcome
	assert.Equal(t, int64(1), attempts("rate_limited")-rateLimitedBefore)
	assert.Equal(t, int64(1), attempts("backpressure")-backpressureBefore)
}

func TestBroadcastRouterCountsOpenCircuitFailover(t *testing.T) {
	// given: the circuit opens after one primary failure
	given := newRouterFixture(t, 1)
	given.primary.responses = []func() (*wdk.PostedTxID, error){transportErrorResponse()}
	failover := &fakeTarget{name: testFailoverName, responses: []func() (*wdk.PostedTxID, error){successResponse(), successResponse()}}
	given.withFailovers(failover)
	given.broadcast()

	circuitOpenBefore := metricPoint(t, "wallet.broadcast.failovers_total", attrs("reason", "circuit_open"))

	// when: the next broadcast finds the circuit open
	given.broadcast()

	// then:
	assert.Equal(t, int64(1), metricPoint(t, "wallet.broadcast.failovers_total", attrs("reason", "circuit_open"))-circuitOpenBefore)
	assert.Equal(t, 1, given.primary.calls, "the open circuit skips the primary")
}

func attrs(keyValues ...string) attribute.Set {
	kvs := make([]attribute.KeyValue, 0, len(keyValues)/2)
	for i := 0; i+1 < len(keyValues); i += 2 {
		kvs = append(kvs, attribute.String(keyValues[i], keyValues[i+1]))
	}
	return attribute.NewSet(kvs...)
}

// metricPoint returns the value of a counter, or the count of a histogram, for the
// data point with exactly the given attributes; 0 when there is none.
func metricPoint(t *testing.T, name string, want attribute.Set) int64 {
	t.Helper()
	var data metricdata.ResourceMetrics
	require.NoError(t, metricsReader.Collect(t.Context(), &data))

	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != name {
				continue
			}
			switch agg := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range agg.DataPoints {
					if dp.Attributes.Equals(&want) {
						return dp.Value
					}
				}
			case metricdata.Histogram[float64]:
				for _, dp := range agg.DataPoints {
					if dp.Attributes.Equals(&want) {
						return int64(dp.Count) //nolint:gosec // G115: test counts are tiny
					}
				}
			default:
				t.Fatalf("unexpected data type %T for %s", m.Data, name)
			}
		}
	}
	return 0
}

func TestBroadcastRouterCountsNoFailoverWithoutFailoverTargets(t *testing.T) {
	// given: only the primary is configured, it fails once and the circuit opens
	given := newRouterFixture(t, 1)
	given.primary.responses = []func() (*wdk.PostedTxID, error){transportErrorResponse()}

	failovers := func(reason string) int64 {
		return metricPoint(t, "wallet.broadcast.failovers_total", attrs("reason", reason))
	}
	primaryFailedBefore, circuitOpenBefore := failovers("primary_failed"), failovers("circuit_open")

	// when: the primary fails, then the next broadcast finds the circuit open
	given.broadcast()
	given.broadcast()

	// then: nothing was routed away from the primary, so no failover is counted
	assert.Equal(t, int64(0), failovers("primary_failed")-primaryFailedBefore)
	assert.Equal(t, int64(0), failovers("circuit_open")-circuitOpenBefore)
}
