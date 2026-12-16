package metrics_test

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/metrics"
)

func TestInitCountersExportZeroSeries(t *testing.T) {
	// when:
	metrics.InitChainCounters(t.Context())
	metrics.InitBroadcastCounters(t.Context())
	metrics.InitArcadeEventsCounters(t.Context())

	byName := collect(t)

	// then: every counter an alert compares against zero is exported before its first event
	assert.Len(t, sumPoints(t, byName, "wallet.chain.reorgs_total"), 1)
	assert.ElementsMatch(t, []string{"circuit_open", "primary_failed"},
		reasons(sumPoints(t, byName, "wallet.broadcast.failovers_total")))
	assert.ElementsMatch(t, []string{"error", "closed"},
		reasons(sumPoints(t, byName, "wallet.arcade.events_reconnects_total")))
}

func TestCircuitStateGauge(t *testing.T) {
	// given:
	unregister, err := metrics.RegisterCircuitStateGauge("Arcade", func() int64 { return 1 })
	require.NoError(t, err)

	// when:
	gauge, ok := collect(t)["wallet.broadcast.circuit_state"].Data.(metricdata.Gauge[int64])

	// then:
	require.True(t, ok)
	require.Len(t, gauge.DataPoints, 1)
	assert.EqualValues(t, 1, gauge.DataPoints[0].Value)
	service, _ := gauge.DataPoints[0].Attributes.Value("service")
	assert.Equal(t, "Arcade", service.AsString())

	// and: nothing is observed once unregistered
	unregister()
	assert.Empty(t, gaugePoints(collect(t), "wallet.broadcast.circuit_state"))
}

func TestChainTipAgeGauge(t *testing.T) {
	// given: no tip known yet
	var age atomic.Int64
	unregister, err := metrics.RegisterChainTipAgeGauge(func() (int64, bool) {
		seconds := age.Load()
		return seconds, seconds > 0
	})
	require.NoError(t, err)
	defer unregister()

	// then: nothing is observed
	assert.Empty(t, gaugePoints(collect(t), "wallet.chain.tip_age_seconds"))

	// when: a tip is known
	age.Store(42)

	// then:
	points := gaugePoints(collect(t), "wallet.chain.tip_age_seconds")
	require.Len(t, points, 1)
	assert.EqualValues(t, 42, points[0].Value)
}

func sumPoints(t *testing.T, byName map[string]metricdata.Metrics, name string) []metricdata.DataPoint[int64] {
	t.Helper()
	sum, ok := byName[name].Data.(metricdata.Sum[int64])
	require.True(t, ok, "%s not exported", name)
	return sum.DataPoints
}

func gaugePoints(byName map[string]metricdata.Metrics, name string) []metricdata.DataPoint[int64] {
	gauge, _ := byName[name].Data.(metricdata.Gauge[int64])
	return gauge.DataPoints
}

func reasons(points []metricdata.DataPoint[int64]) []string {
	result := make([]string, 0, len(points))
	for _, dp := range points {
		reason, _ := dp.Attributes.Value(attribute.Key("reason"))
		result = append(result, reason.AsString())
	}
	return result
}
