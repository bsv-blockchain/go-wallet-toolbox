package service_test

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	testvectors "github.com/bsv-blockchain/universal-test-vectors/pkg/testabilities"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/service"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

type mockBroadcaster struct {
	called          atomic.Int64
	sleep           time.Duration
	returnErr       error
	panicDuringCall error
	// returnResults makes the mock report a success result for every txID.
	returnResults bool
}

func (m *mockBroadcaster) BackgroundBroadcast(ctx context.Context, _ *transaction.Beef, txIDs []string) ([]wdk.ReviewActionResult, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(m.sleep):
		// Simulate a delay for the broadcast operation
	}
	m.called.Add(1)

	switch {
	case m.returnErr != nil:
		return nil, m.returnErr
	case m.panicDuringCall != nil:
		panic(m.panicDuringCall)
	case m.returnResults:
		results := make([]wdk.ReviewActionResult, 0, len(txIDs))
		for _, txID := range txIDs {
			results = append(results, wdk.ReviewActionResult{
				TxID:   primitives.TXIDHexString(txID),
				Status: wdk.ReviewActionResultStatusSuccess,
			})
		}
		return results, nil
	default:
		return nil, nil
	}
}

// KnownTxStatuses reports no stored transactions, so no parent is waited for.
func (m *mockBroadcaster) KnownTxStatuses(context.Context, []string) (map[string]wdk.ProvenTxReqStatus, error) {
	return nil, nil
}

func (m *mockBroadcaster) waitForBroadcastCalls(t testing.TB, count int64) {
	timeout := time.After(5 * time.Second)
	for m.called.Load() < count {
		select {
		case <-timeout:
			t.Fatalf("expected %d calls to Broadcast, but got %d", count, m.called.Load())
			return
		default:
			time.Sleep(50 * time.Millisecond)
		}
	}
}

func broadcastItemsGenerator(length int) iter.Seq[testvectors.TransactionSpec] {
	return func(yield func(item testvectors.TransactionSpec) bool) {
		for i := 0; i < length; i++ {
			txSpec := testvectors.GivenTX().
				WithInput(100).
				WithP2PKHOutput(99).
				WithOPReturn(fmt.Sprintf("test-%d", i))

			if !yield(txSpec) {
				return
			}
		}
	}
}

func loggerForTestBroadcaster() (*slog.Logger, *logging.TestWriter) {
	stringWriter := &logging.TestWriter{}
	logger := logging.New().
		WithLevel(defs.LogLevelDebug).
		WithHandler(defs.TextHandler, stringWriter).
		Logger()

	return logger, stringWriter
}

func TestBackgroundBroadcaster_HappyPath(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		length int
	}{
		"single": {
			length: 1,
		},
		"two": {
			length: 2,
		},
		"max channel size": {
			length: service.BackgroundBroadcasterChannelSize,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			mockBroadcast := &mockBroadcaster{}

			logger, _ := loggerForTestBroadcaster()
			bb := service.NewBackgroundBroadcaster(t.Context(), logger, mockBroadcast, nil, service.Sizing{})
			bb.Start()

			for txSpec := range broadcastItemsGenerator(tt.length) {
				beef, err := transaction.NewBeefFromTransaction(txSpec.TX())
				require.NoError(t, err)

				txIDs := []string{txSpec.ID().String()}

				added := bb.Add(t.Context(), beef, txIDs)
				assert.True(t, added, "item should be added to broadcast channel")
			}

			mockBroadcast.waitForBroadcastCalls(t, int64(tt.length))
			bb.Stop(context.Background())
		})
	}
}

func TestBackgroundBroadcaster_WhenProducerIsSlowerThanConsumer(t *testing.T) {
	mockBroadcast := &mockBroadcaster{}

	logger, _ := loggerForTestBroadcaster()
	bb := service.NewBackgroundBroadcaster(t.Context(), logger, mockBroadcast, nil, service.Sizing{})
	bb.Start()

	moreThanChannerSize := 2*service.BackgroundBroadcasterChannelSize + 1

	for txSpec := range broadcastItemsGenerator(moreThanChannerSize) {
		beef, err := transaction.NewBeefFromTransaction(txSpec.TX())
		require.NoError(t, err)

		txIDs := []string{txSpec.ID().String()}

		added := bb.Add(t.Context(), beef, txIDs)
		assert.True(t, added, "item should be added to broadcast channel")

		time.Sleep(time.Millisecond)
	}

	mockBroadcast.waitForBroadcastCalls(t, 1)
	bb.Stop(context.Background())
}

func TestBackgroundBroadcaster_WhenProducerIsFasterThanConsumer(t *testing.T) {
	mockBroadcast := &mockBroadcaster{
		sleep: 5 * time.Second, // Simulate a very slow broadcast so channel fills before consumers drain it
	}

	logger, _ := loggerForTestBroadcaster()
	bb := service.NewBackgroundBroadcaster(t.Context(), logger, mockBroadcast, nil, service.Sizing{})
	bb.Start()

	moreThanChannerSize := 2*service.BackgroundBroadcasterChannelSize + 1

	channelIsFull := false
	for txSpec := range broadcastItemsGenerator(moreThanChannerSize) {
		beef, err := transaction.NewBeefFromTransaction(txSpec.TX())
		require.NoError(t, err)
		txIDs := []string{txSpec.ID().String()}

		added := bb.Add(t.Context(), beef, txIDs)
		if !added {
			channelIsFull = true
			break
		}
	}

	assert.True(t, channelIsFull, "channel should be full at some point")

	bb.Stop(context.Background())
}

func TestBackgroundBroadcast_StopDuringProcessing(t *testing.T) {
	mockBroadcast := &mockBroadcaster{
		sleep: 5 * time.Second, // Long delay ensures Stop() cancels context before any broadcast completes
	}

	logger, _ := loggerForTestBroadcaster()
	bb := service.NewBackgroundBroadcaster(t.Context(), logger, mockBroadcast, nil, service.Sizing{})
	bb.Start()

	const count = 10
	for txSpec := range broadcastItemsGenerator(count) {
		beef, err := transaction.NewBeefFromTransaction(txSpec.TX())
		require.NoError(t, err)
		txIDs := []string{txSpec.ID().String()}

		added := bb.Add(t.Context(), beef, txIDs)
		assert.True(t, added, "item should be added to broadcast channel")
	}
	bb.Stop(context.Background())
	processed := mockBroadcast.called.Load()
	require.Zero(t, processed)
}

func TestBackgroundBroadcast_BroadcasterReturnsError(t *testing.T) {
	mockBroadcast := &mockBroadcaster{
		returnErr: fmt.Errorf("broadcast error"),
	}

	logger, logsBuffer := loggerForTestBroadcaster()
	bb := service.NewBackgroundBroadcaster(t.Context(), logger, mockBroadcast, nil, service.Sizing{})
	bb.Start()

	const count = 10
	for txSpec := range broadcastItemsGenerator(count) {
		beef, err := transaction.NewBeefFromTransaction(txSpec.TX())
		require.NoError(t, err)
		txIDs := []string{txSpec.ID().String()}

		added := bb.Add(t.Context(), beef, txIDs)
		assert.True(t, added, "item should be added to broadcast channel")
	}

	mockBroadcast.waitForBroadcastCalls(t, count)
	assert.Contains(t, logsBuffer.String(), mockBroadcast.returnErr.Error())

	bb.Stop(context.Background())
}

func TestBackgroundBroadcast_BroadcasterPanics(t *testing.T) {
	mockBroadcast := &mockBroadcaster{
		panicDuringCall: fmt.Errorf("broadcast panic"),
	}

	logger, logsBuffer := loggerForTestBroadcaster()
	bb := service.NewBackgroundBroadcaster(t.Context(), logger, mockBroadcast, nil, service.Sizing{})
	bb.Start()

	const count = 10
	for txSpec := range broadcastItemsGenerator(count) {
		beef, err := transaction.NewBeefFromTransaction(txSpec.TX())
		require.NoError(t, err)
		txIDs := []string{txSpec.ID().String()}

		added := bb.Add(t.Context(), beef, txIDs)
		assert.True(t, added, "item should be added to broadcast channel")
	}

	mockBroadcast.waitForBroadcastCalls(t, count)
	assert.Contains(t, logsBuffer.String(), mockBroadcast.panicDuringCall.Error())

	bb.Stop(context.Background())
}

// TestSizingDefaultsStaySmall guards the delayed-broadcast pool's default size.
// Every storage provider starts this pool eagerly, so a large default multiplies
// across the many short-lived providers a test suite creates — raising it to 128
// workers with a 50k buffer once made the Postgres suite exceed its 30m budget.
// High-rate deployments opt in through Sizing instead.
func TestSizingDefaultsStaySmall(t *testing.T) {
	testLogger, _ := loggerForTestBroadcaster()
	zero := service.Sizing{}
	require.LessOrEqual(t, service.BackgroundBroadcasterWorkerCount, 16,
		"default worker count is paid by every provider, including test ones")

	bb := service.NewBackgroundBroadcaster(t.Context(), testLogger, &mockBroadcaster{}, nil, zero)
	require.NotNil(t, bb)

	// An explicit sizing is honored, which is how the throughput strategy
	// buys enough acceptance capacity to keep pace with createAction.
	sized := service.NewBackgroundBroadcaster(t.Context(), testLogger, &mockBroadcaster{}, nil,
		service.Sizing{Workers: 64, ChannelSize: 4096})
	require.NotNil(t, sized)
}

func TestBackgroundBroadcaster_SlowSubscriberMissesNoEvents(t *testing.T) {
	// given: a subscriber channel far smaller than the burst
	const count = 200
	mockBroadcast := &mockBroadcaster{returnResults: true}
	events := make(chan wdk.CurrentTxStatus, 1)

	logger, _ := loggerForTestBroadcaster()
	bb := service.NewBackgroundBroadcaster(t.Context(), logger, mockBroadcast, events, service.Sizing{})
	bb.Start()

	// when: the whole burst is broadcast while nobody reads the channel
	sent := map[string]bool{}
	for txSpec := range broadcastItemsGenerator(count) {
		beef, err := transaction.NewBeefFromTransaction(txSpec.TX())
		require.NoError(t, err)
		txID := txSpec.ID().String()
		sent[txID] = true

		require.True(t, bb.Add(t.Context(), beef, []string{txID}))
	}

	// then: the workers were not held back by the full channel
	mockBroadcast.waitForBroadcastCalls(t, count)

	// and: the slow subscriber still receives an event for every transaction
	received := map[string]bool{}
	for range count {
		select {
		case ev := <-events:
			received[ev.TxID] = true
			time.Sleep(time.Millisecond)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out after %d of %d events", len(received), count)
		}
	}
	assert.Equal(t, sent, received)

	bb.Stop(context.Background())
	assert.NotPanics(t, func() { close(events) }, "nothing sends after Stop")
}

func TestBackgroundBroadcaster_StopHonoursCallerContextWhileSubscriberIsNotReading(t *testing.T) {
	t.Parallel()

	const items = 5

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := map[string]struct {
		newCtx func(t *testing.T) context.Context
	}{
		"already cancelled context": {
			newCtx: func(*testing.T) context.Context { return cancelled },
		},
		"short deadline": {
			newCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				t.Cleanup(cancel)
				return ctx
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// given: broadcasts whose tx-broadcasted events nobody is reading
			mockBroadcast := &mockBroadcaster{returnResults: true}
			txBroadcastedCh := make(chan wdk.CurrentTxStatus, 1)

			logger, _ := loggerForTestBroadcaster()
			bb := service.NewBackgroundBroadcaster(t.Context(), logger, mockBroadcast, txBroadcastedCh, service.Sizing{})
			bb.Start()

			for txSpec := range broadcastItemsGenerator(items) {
				beef, err := transaction.NewBeefFromTransaction(txSpec.TX())
				require.NoError(t, err)
				require.True(t, bb.Add(t.Context(), beef, []string{txSpec.ID().String()}))
			}
			mockBroadcast.waitForBroadcastCalls(t, items)

			// when: the broadcaster is stopped with a context that ends long before the default drain timeout
			stopped := make(chan struct{})
			go func() {
				bb.Stop(tt.newCtx(t))
				close(stopped)
			}()

			// then: Stop gives up on the backlog instead of waiting for the subscriber
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("Stop did not honour the caller's context")
			}

			// and: nothing sends anymore, so the owner can still close the channel
			assert.NotPanics(t, func() { close(txBroadcastedCh) })
		})
	}
}

// rateLimitedBroadcaster reports the first calls as rate limited, then accepts everything.
type rateLimitedBroadcaster struct {
	mockBroadcaster

	limitedCalls int64
}

func (b *rateLimitedBroadcaster) BackgroundBroadcast(_ context.Context, _ *transaction.Beef, txIDs []string) ([]wdk.ReviewActionResult, error) {
	result := wdk.ReviewActionResult{TxID: primitives.TXIDHexString(txIDs[0]), Status: wdk.ReviewActionResultStatusSuccess}
	if b.called.Add(1) <= b.limitedCalls {
		result.Status = wdk.ReviewActionResultStatusServiceError
		result.Errors = wdk.ReviewActionErrors{"Arcade": wdk.ErrBroadcastRateLimited}
	}
	return []wdk.ReviewActionResult{result}, nil
}

func TestBackgroundBroadcaster_RequeuesRateLimitedTxWithoutAnEvent(t *testing.T) {
	// given: a broadcaster over its rate limit for the first two posts
	broadcast := &rateLimitedBroadcaster{limitedCalls: 2}
	events := make(chan wdk.CurrentTxStatus, 10)
	logger, _ := loggerForTestBroadcaster()
	bb := service.NewBackgroundBroadcaster(t.Context(), logger, broadcast, events, service.Sizing{})
	bb.Start()

	// when:
	txSpec := testvectors.GivenTX().WithInput(100).WithP2PKHOutput(99)
	beef, err := transaction.NewBeefFromTransaction(txSpec.TX())
	require.NoError(t, err)
	require.True(t, bb.Add(t.Context(), beef, []string{txSpec.ID().String()}))
	broadcast.waitForBroadcastCalls(t, 3)
	bb.Stop(t.Context())

	// then: the only event is the success
	require.Len(t, events, 1)
	event := <-events
	assert.Equal(t, wdk.ReviewActionResultStatusSuccess.ToStandardizedStatus(), event.Status)
	assert.Nil(t, event.Error)
}
