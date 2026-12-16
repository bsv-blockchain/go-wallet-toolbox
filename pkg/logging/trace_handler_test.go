package logging_test

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/otel/trace"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
)

func TestWithTraceContext(t *testing.T) {
	// given:
	var logs bytes.Buffer
	logger := slog.New(logging.WithTraceContext(slog.NewTextHandler(&logs, nil))).With("component", "test")

	spanCtx := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x0a, 0x0b},
		SpanID:     trace.SpanID{0x0c},
		TraceFlags: trace.FlagsSampled,
	})

	// when: logged with a span in the context
	logger.InfoContext(trace.ContextWithSpanContext(t.Context(), spanCtx), "with span")

	// then: the trace and span ids are attached, after the logger's own attributes
	assert.Contains(t, logs.String(), "component=test trace_id="+spanCtx.TraceID().String()+" span_id="+spanCtx.SpanID().String())

	// when: logged without a span
	logs.Reset()
	logger.InfoContext(context.Background(), "without span")

	// then:
	assert.NotContains(t, logs.String(), "trace_id")
}
