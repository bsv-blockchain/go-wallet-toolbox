package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/service"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// spanRecordingBroadcaster reports the span context each background post runs under.
type spanRecordingBroadcaster struct {
	spans chan trace.SpanContext
	err   error
}

func (s *spanRecordingBroadcaster) BackgroundBroadcast(ctx context.Context, _ *transaction.Beef, _ []string) ([]wdk.ReviewActionResult, error) {
	s.spans <- trace.SpanContextFromContext(ctx)
	return nil, s.err
}

func (s *spanRecordingBroadcaster) KnownTxStatuses(context.Context, []string) (map[string]wdk.ProvenTxReqStatus, error) {
	return nil, nil
}

func TestBackgroundBroadcaster_PostJoinsTraceOfQueuingRequest(t *testing.T) {
	// given: the post fails, so the broadcaster logs the failure under the post's context
	rec := &spanRecordingBroadcaster{spans: make(chan trace.SpanContext, 1), err: errors.New("post failed")}
	logger, logs := loggerForTestBroadcaster()
	bb := service.NewBackgroundBroadcaster(t.Context(), logger, rec, nil, service.Sizing{Workers: 1})
	bb.Start()
	defer bb.Stop(context.Background())

	requestSpan := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x01, 0x02},
		SpanID:     trace.SpanID{0x03},
		TraceFlags: trace.FlagsSampled,
	})
	requestCtx := trace.ContextWithSpanContext(t.Context(), requestSpan)

	// when: the request queues a tx
	for txSpec := range broadcastItemsGenerator(1) {
		beef, err := transaction.NewBeefFromTransaction(txSpec.TX())
		require.NoError(t, err)
		require.True(t, bb.Add(requestCtx, beef, []string{txSpec.ID().String()}))
	}

	// then: the background post runs in the request's trace
	select {
	case got := <-rec.spans:
		assert.Equal(t, requestSpan.TraceID(), got.TraceID())
		assert.Equal(t, requestSpan.SpanID(), got.SpanID())
	case <-time.After(5 * time.Second):
		t.Fatal("background post not called")
	}

	// and: its failure log carries the request's trace id
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "Failed to broadcast transaction")
	}, 5*time.Second, 10*time.Millisecond)
	assert.Contains(t, logs.String(), "trace_id="+requestSpan.TraceID().String())
}
