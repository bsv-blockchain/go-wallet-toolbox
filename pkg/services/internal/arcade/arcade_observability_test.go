package arcade_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/arcade"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/telemetry"
)

// metricsReader is installed once for the whole test binary: instruments bind to
// the telemetry provider on first use, so assertions compare before/after deltas.
var metricsReader = sdkmetric.NewManualReader()

func TestMain(m *testing.M) {
	telemetry.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricsReader)))
	os.Exit(m.Run())
}

func TestCallbackTokenNeverLogged(t *testing.T) {
	t.Run("resty debug request log", func(t *testing.T) {
		// given:
		recorder := newAuthRecorder()
		server := recorder.server(t)

		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		service := arcade.New(logger, resty.New(), defaultConfig(server.URL))

		// when:
		_, err := service.PostEF(t.Context(), testEFHex, testTxID)
		require.NoError(t, err)

		// then: the header was logged (debug is on) but its value was not
		require.Contains(t, strings.ToLower(logs.String()), "x-callbacktoken")
		assert.NotContains(t, logs.String(), testCallbackToken)
	})

	t.Run("events stream connection error", func(t *testing.T) {
		// given: nothing listens, so every connect fails with a *url.Error carrying the events URL
		server := httptest.NewServer(http.NotFoundHandler())
		server.Close()

		var logs bytes.Buffer
		service := arcade.New(slog.New(slog.NewTextHandler(&logs, nil)), resty.New(), defaultConfig(server.URL))

		reconnectsBefore := eventsReconnects(t, "error")

		// when: the stream fails once and the backoff outlives the context
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		_ = service.StreamEvents(ctx, "", func(arcade.StatusEvent) error { return nil })

		// then: the failure is logged with the token masked
		require.Contains(t, logs.String(), "arcade events stream interrupted")
		assert.Contains(t, logs.String(), "REDACTED")
		assert.NotContains(t, logs.String(), testCallbackToken)

		// and: the reconnect is counted
		assert.Equal(t, int64(1), eventsReconnects(t, "error")-reconnectsBefore)
	})
}

func eventsReconnects(t *testing.T, reason string) int64 {
	t.Helper()
	var data metricdata.ResourceMetrics
	require.NoError(t, metricsReader.Collect(t.Context(), &data))

	want := attribute.NewSet(attribute.String("reason", reason))
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok || m.Name != "wallet.arcade.events_reconnects_total" {
				continue
			}
			for _, dp := range sum.DataPoints {
				if dp.Attributes.Equals(&want) {
					return dp.Value
				}
			}
		}
	}
	return 0
}
