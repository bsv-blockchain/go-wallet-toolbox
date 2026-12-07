package monitor_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/monitor"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/monitor/internal/testabilities"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// fakeStreamer emits a scripted list of events then blocks until ctx is done.
type fakeStreamer struct {
	events []wdk.BroadcastStatusEvent

	mu          sync.Mutex
	lastEventID string // captured on first call; protected by mu

	// started is closed once BroadcastStatusEvents has been entered and
	// lastEventID has been captured.  Tests can wait on this channel to ensure
	// the goroutine has progressed past the cursor read before asserting.
	started chan struct{}
}

func newFakeStreamer(events []wdk.BroadcastStatusEvent) *fakeStreamer {
	return &fakeStreamer{events: events, started: make(chan struct{})}
}

func (f *fakeStreamer) LastEventID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastEventID
}

func (f *fakeStreamer) BroadcastStatusEvents(ctx context.Context, lastEventID string, onEvent func(wdk.BroadcastStatusEvent) error) error {
	f.mu.Lock()
	f.lastEventID = lastEventID
	f.mu.Unlock()

	// Signal once that BroadcastStatusEvents has been entered and lastEventID set.
	select {
	case <-f.started:
		// already closed (reconnect attempt) — do nothing
	default:
		close(f.started)
	}

	for _, ev := range f.events {
		if err := onEvent(ev); err != nil {
			return err
		}
	}
	// Block until ctx done (simulates the real SSE stream staying connected).
	<-ctx.Done()
	return nil
}

// fakeErrorStorage wraps MockStorage and injects errors for specific events.
type fakeErrorStorage struct {
	*testabilities.MockStorage

	errOnTxID string
	// errResult is returned with the injected error, as the storage does for a known tx
	// whose apply failed. Nil means it is not known whether the tx is known.
	errResult *wdk.ExternalTxStatusUpdateResult
}

func (f *fakeErrorStorage) ProcessExternalTxStatusUpdate(ctx context.Context, ev wdk.BroadcastStatusEvent, resolveUnchanged bool) (*wdk.ExternalTxStatusUpdateResult, error) {
	if ev.TxID == f.errOnTxID {
		return f.errResult, errors.New("injected storage error")
	}
	return f.MockStorage.ProcessExternalTxStatusUpdate(ctx, ev, resolveUnchanged)
}

// newTestDaemon builds a Daemon wired to the supplied storage and streamer.
func newTestDaemon(t *testing.T, logger *slog.Logger, storage monitor.MonitoredStorage, streamer monitor.BroadcastEventStreamer) *monitor.Daemon {
	t.Helper()

	var opts []monitor.DaemonEventOption
	if streamer != nil {
		opts = append(opts, monitor.WithBroadcastEventStream(streamer))
	}

	daemon, err := monitor.NewDaemon(logger, storage, monitor.DefaultDaemonEventOptions(opts...))
	require.NoError(t, err)

	t.Cleanup(func() { _ = daemon.Stop(context.Background()) })
	return daemon
}

func TestBroadcastEvents_LastEventIDPassedToStreamer(t *testing.T) {
	t.Parallel()

	logger := logging.NewTestLogger(t)
	storage := &testabilities.MockStorage{}
	// Pre-seed a last-event-id in storage.
	require.NoError(t, storage.SetKeyValue(t.Context(), monitor.LastEventIDKey, []byte("cursor-42")))

	streamer := newFakeStreamer(nil)

	ctx, cancel := context.WithCancel(t.Context())
	daemon := newTestDaemon(t, logger, storage, streamer)
	require.NoError(t, daemon.Start(ctx, nil))

	// Wait until BroadcastStatusEvents has been entered and lastEventID captured
	// before asserting — this prevents a data race between the goroutine write
	// and the test read.
	select {
	case <-streamer.started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for BroadcastStatusEvents to be entered")
	}

	cancel() // let the goroutine exit cleanly

	assert.Equal(t, "cursor-42", streamer.LastEventID())
}

func TestBroadcastEvents_EventsForwardedToStorage(t *testing.T) {
	t.Parallel()

	logger := logging.NewTestLogger(t)
	storage := &testabilities.MockStorage{}
	streamer := newFakeStreamer([]wdk.BroadcastStatusEvent{
		{EventID: "1", TxID: "aa"},
		{EventID: "2", TxID: "bb"},
		{EventID: "3", TxID: "cc"},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	daemon := newTestDaemon(t, logger, storage, streamer)
	require.NoError(t, daemon.Start(ctx, nil))

	// Wait until all three events have been processed.
	require.Eventually(t, func() bool { return storage.ProcessExternalTxStatusUpdateCalled.Load() >= 3 }, 5*time.Second, time.Millisecond)

	// Events apply through a bounded worker pool, so arrival order at storage
	// is not guaranteed — assert on the set.
	events := storage.ExternalEvents()
	require.Len(t, events, 3)
	got := make([]string, 0, len(events))
	for _, ev := range events {
		got = append(got, ev.TxID)
	}
	assert.ElementsMatch(t, []string{"aa", "bb", "cc"}, got)
}

func TestBroadcastEvents_EventIDPersistedPerBatch(t *testing.T) {
	t.Parallel()

	logger := logging.NewTestLogger(t)
	storage := &testabilities.MockStorage{}
	streamer := newFakeStreamer([]wdk.BroadcastStatusEvent{
		{EventID: "evt-1", TxID: "aa"},
		{EventID: "evt-2", TxID: "bb"},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	daemon := newTestDaemon(t, logger, storage, streamer)
	require.NoError(t, daemon.Start(ctx, nil))

	// Events apply in batches with one cursor write per batch; regardless of
	// batching, the durable cursor must end at the newest event ID.
	require.Eventually(t, func() bool {
		val, found, err := storage.GetKeyValue(t.Context(), monitor.LastEventIDKey)
		return err == nil && found && string(val) == "evt-2"
	}, 5*time.Second, time.Millisecond)
}

func TestBroadcastEvents_ProvenEventsForwarded(t *testing.T) {
	t.Parallel()

	logger := logging.NewTestLogger(t)

	provenCh := make(chan wdk.CurrentTxStatus, 10)

	// Use a storage that returns a proven result for one event.
	storage := &provenMockStorage{
		MockStorage:  &testabilities.MockStorage{},
		provenTxID:   "proven-tx",
		provenResult: wdk.TxSynchronizedStatus{TxID: "proven-tx", Status: wdk.ProvenTxStatusCompleted},
	}

	streamer := newFakeStreamer([]wdk.BroadcastStatusEvent{
		{EventID: "e1", TxID: "proven-tx"},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	opts := []monitor.DaemonEventOption{
		monitor.WithBroadcastEventStream(streamer),
		monitor.WithProvenTxChannel(provenCh),
	}
	daemon, err := monitor.NewDaemon(logger, storage, monitor.DefaultDaemonEventOptions(opts...))
	require.NoError(t, err)
	t.Cleanup(func() { _ = daemon.Stop(context.Background()) })
	require.NoError(t, daemon.Start(ctx, nil))

	// Wait until the proven event lands on the channel.
	var msg wdk.CurrentTxStatus
	require.Eventually(t, func() bool {
		select {
		case msg = <-provenCh:
			return true
		default:
			return false
		}
	}, 5*time.Second, time.Millisecond)

	assert.Equal(t, "proven-tx", msg.TxID)
}

// Every stream event for a known tx is forwarded on the broadcaster status channel,
// with its status mapped to a StandardizedTxStatus. A stream event that advances the tx out of unsent/sending is reported
// as "broadcasted" on the broadcasted channel (its POST result was not applied, so
// the broadcast path does not report it); other state changes go to the proven channel.
func TestBroadcastEvents_RawStatusesForwardedAndBroadcastedRouted(t *testing.T) {
	t.Parallel()

	logger := logging.NewTestLogger(t)
	broadcastedCh := make(chan wdk.CurrentTxStatus, 10)
	provenCh := make(chan wdk.CurrentTxStatus, 10)
	rawCh := make(chan wdk.CurrentTxStatus, 10)

	storage := &testabilities.MockStorage{
		ExternalTxStatusResult: func(ev wdk.BroadcastStatusEvent) *wdk.ExternalTxStatusUpdateResult {
			known := &wdk.ExternalTxStatusUpdateResult{Known: true, Reference: "ref-" + ev.TxID, Labels: []string{"label"}}
			switch ev.TxID {
			case "unknown-tx":
				return &wdk.ExternalTxStatusUpdateResult{Known: false}
			case "advanced-tx":
				known.Synchronized = []wdk.TxSynchronizedStatus{{TxID: ev.TxID, Status: wdk.ProvenTxStatusUnmined}}
			case "mined-tx":
				known.Synchronized = []wdk.TxSynchronizedStatus{{TxID: ev.TxID, Status: wdk.ProvenTxStatusCompleted}}
			}
			return known
		},
	}

	streamer := newFakeStreamer([]wdk.BroadcastStatusEvent{
		{EventID: "e1", TxID: "unknown-tx", Status: "RECEIVED"},
		{EventID: "e2", TxID: "seen-tx", Status: "SEEN_ON_NETWORK"},
		{EventID: "e3", TxID: "advanced-tx", Status: "RECEIVED"},
		{EventID: "e4", TxID: "mined-tx", Status: "MINED"},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	daemon, err := monitor.NewDaemon(logger, storage, monitor.DefaultDaemonEventOptions(
		monitor.WithBroadcastEventStream(streamer),
		monitor.WithBroadcastedTxChannel(broadcastedCh),
		monitor.WithProvenTxChannel(provenCh),
		monitor.WithBroadcasterStatusChannel(rawCh),
	))
	require.NoError(t, err)
	require.NoError(t, daemon.Start(ctx, nil))

	raw := map[string]wdk.CurrentTxStatus{}
	require.Eventually(t, func() bool {
		select {
		case msg := <-rawCh:
			raw[msg.TxID] = msg
		default:
		}
		return len(raw) == 3
	}, 5*time.Second, time.Millisecond)

	// Stop drains the queues, so everything published is on the channels now.
	cancel()
	require.NoError(t, daemon.Stop(context.Background()))

	assert.NotContains(t, raw, "unknown-tx")
	assert.Equal(t, wdk.TxUpdateStatusSeenOnNetwork, raw["seen-tx"].Status)
	assert.Equal(t, wdk.TxUpdateStatusReceived, raw["advanced-tx"].Status)
	assert.Equal(t, wdk.TxUpdateStatusMined, raw["mined-tx"].Status)
	assert.Equal(t, "ref-mined-tx", raw["mined-tx"].Reference)
	assert.Equal(t, []string{"label"}, raw["mined-tx"].Labels)
	assert.Empty(t, rawCh)

	require.Len(t, broadcastedCh, 1)
	msg := <-broadcastedCh
	assert.Equal(t, "advanced-tx", msg.TxID)
	assert.Equal(t, wdk.TxUpdateStatusBroadcasted, msg.Status)

	require.Len(t, provenCh, 1)
	msg = <-provenCh
	assert.Equal(t, "mined-tx", msg.TxID)
	assert.Equal(t, wdk.TxUpdateStatusMined, msg.Status)
}

func TestBroadcastEvents_StorageErrorDoesNotStopStream(t *testing.T) {
	t.Parallel()

	logger := logging.NewTestLogger(t)
	inner := &testabilities.MockStorage{}
	storage := &fakeErrorStorage{
		MockStorage: inner,
		errOnTxID:   "bad-tx", // storage.ProcessExternalTxStatusUpdate will fail for this tx
	}

	streamer := newFakeStreamer([]wdk.BroadcastStatusEvent{
		{EventID: "e1", TxID: "bad-tx"},  // will error
		{EventID: "e2", TxID: "good-tx"}, // must still be processed
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	daemon := newTestDaemon(t, logger, storage, streamer)
	require.NoError(t, daemon.Start(ctx, nil))

	// Wait until the good-tx is processed by the inner mock.
	require.Eventually(t, func() bool {
		events := inner.ExternalEvents()
		for _, e := range events {
			if e.TxID == "good-tx" {
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond)
}

// An event for a known tx whose apply fails (e.g. a MINED frame whose merkle root the
// chain tracker cannot verify yet) is still forwarded on the broadcaster status channel:
// the cursor moves past it, so it is never replayed. It changed nothing, so nothing else
// is published.
func TestBroadcastEvents_FailedApplyForKnownTxStillForwarded(t *testing.T) {
	t.Parallel()

	logger := logging.NewTestLogger(t)
	ch := make(chan wdk.CurrentTxStatus, 10)
	storage := &fakeErrorStorage{
		MockStorage: &testabilities.MockStorage{},
		errOnTxID:   "failing-tx",
		errResult:   &wdk.ExternalTxStatusUpdateResult{Known: true, Reference: "ref-failing-tx"},
	}
	streamer := newFakeStreamer([]wdk.BroadcastStatusEvent{
		{EventID: "e1", TxID: "failing-tx", Status: "MINED", BlockHash: "block-hash", BlockHeight: 100},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	daemon, err := monitor.NewDaemon(logger, storage, monitor.DefaultDaemonEventOptions(
		monitor.WithBroadcastEventStream(streamer),
		monitor.WithBroadcastedTxChannel(ch),
		monitor.WithProvenTxChannel(ch),
		monitor.WithBroadcasterStatusChannel(ch),
	))
	require.NoError(t, err)
	require.NoError(t, daemon.Start(ctx, nil))

	var msg wdk.CurrentTxStatus
	select {
	case msg = <-ch:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the event of the failed apply was not forwarded")
	}

	cancel()
	require.NoError(t, daemon.Stop(context.Background()))

	assert.Equal(t, "failing-tx", msg.TxID)
	assert.Equal(t, wdk.TxUpdateStatusMined, msg.Status)
	assert.Equal(t, "block-hash", msg.BlockHash)
	assert.Equal(t, "ref-failing-tx", msg.Reference)
	assert.Empty(t, ch, "a failed apply changed nothing, so it publishes no broadcasted or proven event")
}

func TestBroadcastEvents_EventIDPersistedOnStorageError(t *testing.T) {
	t.Parallel()

	logger := logging.NewTestLogger(t)
	inner := &testabilities.MockStorage{}
	storage := &fakeErrorStorage{
		MockStorage: inner,
		errOnTxID:   "bad-tx",
	}

	streamer := newFakeStreamer([]wdk.BroadcastStatusEvent{
		{EventID: "cursor-bad", TxID: "bad-tx"},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	daemon := newTestDaemon(t, logger, storage, streamer)
	require.NoError(t, daemon.Start(ctx, nil))

	// Wait until the key-value is persisted (SetKeyValue is on the inner mock).
	require.Eventually(t, func() bool { return inner.SetKeyValueCalled.Load() >= 1 }, 5*time.Second, time.Millisecond)

	val, found, err := inner.GetKeyValue(t.Context(), monitor.LastEventIDKey)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "cursor-bad", string(val))
}

// provenMockStorage wraps MockStorage and returns a proven result for a specific tx.
type provenMockStorage struct {
	*testabilities.MockStorage

	provenTxID   string
	provenResult wdk.TxSynchronizedStatus
}

func (p *provenMockStorage) ProcessExternalTxStatusUpdate(ctx context.Context, ev wdk.BroadcastStatusEvent, _ bool) (*wdk.ExternalTxStatusUpdateResult, error) {
	p.ProcessExternalTxStatusUpdateCalled.Add(1)
	if ev.TxID == p.provenTxID {
		return &wdk.ExternalTxStatusUpdateResult{Known: true, Synchronized: []wdk.TxSynchronizedStatus{p.provenResult}}, nil
	}
	return nil, nil
}

// One channel can be passed to all three outbound options: every event lands on it, and
// for each tx the broadcaster status comes before the state change it caused.
func TestBroadcastEvents_SharedChannelForAllOptions(t *testing.T) {
	t.Parallel()

	logger := logging.NewTestLogger(t)
	ch := make(chan wdk.CurrentTxStatus, 10)

	storage := &testabilities.MockStorage{
		ExternalTxStatusResult: func(ev wdk.BroadcastStatusEvent) *wdk.ExternalTxStatusUpdateResult {
			known := &wdk.ExternalTxStatusUpdateResult{Known: true, Reference: "ref-" + ev.TxID}
			switch ev.TxID {
			case "advanced-tx":
				known.Synchronized = []wdk.TxSynchronizedStatus{{TxID: ev.TxID, Status: wdk.ProvenTxStatusUnmined}}
			case "mined-tx":
				known.Synchronized = []wdk.TxSynchronizedStatus{{TxID: ev.TxID, Status: wdk.ProvenTxStatusCompleted}}
			}
			return known
		},
	}

	streamer := newFakeStreamer([]wdk.BroadcastStatusEvent{
		{EventID: "e1", TxID: "advanced-tx", Status: "RECEIVED"},
		{EventID: "e2", TxID: "mined-tx", Status: "MINED", BlockHash: "block-hash", BlockHeight: 100},
		{EventID: "e3", TxID: "rejected-tx", Status: "REJECTED", ExtraInfo: "bad script", CompetingTxs: []string{"other-tx"}},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	daemon, err := monitor.NewDaemon(logger, storage, monitor.DefaultDaemonEventOptions(
		monitor.WithBroadcastEventStream(streamer),
		monitor.WithBroadcastedTxChannel(ch),
		monitor.WithProvenTxChannel(ch),
		monitor.WithBroadcasterStatusChannel(ch),
	))
	require.NoError(t, err)
	require.NoError(t, daemon.Start(ctx, nil))

	byTx := map[string][]wdk.CurrentTxStatus{}
	received := 0
	require.Eventually(t, func() bool {
		select {
		case msg := <-ch:
			byTx[msg.TxID] = append(byTx[msg.TxID], msg)
			received++
		default:
		}
		return received == 5
	}, 5*time.Second, time.Millisecond)

	cancel()
	require.NoError(t, daemon.Stop(context.Background()))
	assert.Empty(t, ch)

	statuses := func(txID string) []wdk.StandardizedTxStatus {
		out := make([]wdk.StandardizedTxStatus, 0, len(byTx[txID]))
		for _, msg := range byTx[txID] {
			out = append(out, msg.Status)
		}
		return out
	}
	assert.Equal(t, []wdk.StandardizedTxStatus{wdk.TxUpdateStatusReceived, wdk.TxUpdateStatusBroadcasted}, statuses("advanced-tx"))
	assert.Equal(t, []wdk.StandardizedTxStatus{wdk.TxUpdateStatusMined, wdk.TxUpdateStatusMined}, statuses("mined-tx"))
	assert.Equal(t, []wdk.StandardizedTxStatus{wdk.TxUpdateStatusInvalidTx}, statuses("rejected-tx"))

	minedRaw := byTx["mined-tx"][0]
	assert.Equal(t, "block-hash", minedRaw.BlockHash)
	assert.Equal(t, uint32(100), minedRaw.BlockHeight)
	assert.Equal(t, "ref-mined-tx", minedRaw.Reference)

	rejected := byTx["rejected-tx"][0]
	require.NotNil(t, rejected.Error)
	assert.Equal(t, []string{"other-tx"}, rejected.Error.CompetingTxs)
	require.Contains(t, rejected.Error.Errors, defs.ArcadeServiceName)
	assert.EqualError(t, rejected.Error.Errors[defs.ArcadeServiceName], "bad script")
}

// Events of one tx that land in the same batch are published in stream order, even when
// the apply of an earlier event is slower than the later ones.
func TestBroadcastEvents_SameTxEventsPublishedInStreamOrder(t *testing.T) {
	t.Parallel()

	logger := logging.NewTestLogger(t)
	ch := make(chan wdk.CurrentTxStatus, 10)

	storage := &testabilities.MockStorage{
		ExternalTxStatusResult: func(ev wdk.BroadcastStatusEvent) *wdk.ExternalTxStatusUpdateResult {
			result := &wdk.ExternalTxStatusUpdateResult{Known: true}
			switch ev.Status {
			case "RECEIVED":
				// Stands in for the write that moves the tx from sending to unmined.
				time.Sleep(50 * time.Millisecond)
				result.Synchronized = []wdk.TxSynchronizedStatus{{TxID: ev.TxID, Status: wdk.ProvenTxStatusUnmined}}
			case "MINED":
				result.Synchronized = []wdk.TxSynchronizedStatus{{TxID: ev.TxID, Status: wdk.ProvenTxStatusCompleted}}
			}
			return result
		},
	}

	streamer := newFakeStreamer([]wdk.BroadcastStatusEvent{
		{EventID: "e1", TxID: "tx", Status: "RECEIVED"},
		{EventID: "e2", TxID: "tx", Status: "SEEN_ON_NETWORK"},
		{EventID: "e3", TxID: "tx", Status: "SEEN_MULTIPLE_NODES"},
		{EventID: "e4", TxID: "tx", Status: "MINED"},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	daemon, err := monitor.NewDaemon(logger, storage, monitor.DefaultDaemonEventOptions(
		monitor.WithBroadcastEventStream(streamer),
		monitor.WithBroadcastedTxChannel(ch),
		monitor.WithProvenTxChannel(ch),
		monitor.WithBroadcasterStatusChannel(ch),
	))
	require.NoError(t, err)
	require.NoError(t, daemon.Start(ctx, nil))

	var statuses []wdk.StandardizedTxStatus
	require.Eventually(t, func() bool {
		select {
		case msg := <-ch:
			statuses = append(statuses, msg.Status)
		default:
		}
		return len(statuses) == 6
	}, 5*time.Second, time.Millisecond)

	cancel()
	require.NoError(t, daemon.Stop(context.Background()))

	assert.Equal(t, []wdk.StandardizedTxStatus{
		wdk.TxUpdateStatusReceived,
		wdk.TxUpdateStatusBroadcasted,
		wdk.TxUpdateStatusSeenOnNetwork,
		wdk.TxUpdateStatusSeenMultipleNodes,
		wdk.TxUpdateStatusMined,
		wdk.TxUpdateStatusMined,
	}, statuses)
}

// Without a broadcaster status subscriber the storage is not asked to look up the
// reference and labels of events that change nothing.
func TestBroadcastEvents_UnchangedEventsResolvedOnlyWithSubscriber(t *testing.T) {
	t.Parallel()

	events := []wdk.BroadcastStatusEvent{
		{EventID: "e1", TxID: "tx-1", Status: "SEEN_ON_NETWORK"},
		{EventID: "e2", TxID: "tx-2", Status: "SEEN_ON_NETWORK"},
	}
	known := func(wdk.BroadcastStatusEvent) *wdk.ExternalTxStatusUpdateResult {
		return &wdk.ExternalTxStatusUpdateResult{Known: true}
	}

	run := func(t *testing.T, opts ...monitor.DaemonEventOption) *testabilities.MockStorage {
		storage := &testabilities.MockStorage{ExternalTxStatusResult: known}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		opts = append(opts, monitor.WithBroadcastEventStream(newFakeStreamer(events)))
		daemon, err := monitor.NewDaemon(logging.NewTestLogger(t), storage, monitor.DefaultDaemonEventOptions(opts...))
		require.NoError(t, err)
		require.NoError(t, daemon.Start(ctx, nil))

		require.Eventually(t, func() bool {
			return storage.ProcessExternalTxStatusUpdateCalled.Load() == int64(len(events))
		}, 5*time.Second, time.Millisecond)

		cancel()
		require.NoError(t, daemon.Stop(context.Background()))
		return storage
	}

	t.Run("no subscriber", func(t *testing.T) {
		storage := run(t, monitor.WithProvenTxChannel(make(chan wdk.CurrentTxStatus, 10)))
		assert.Zero(t, storage.ResolveUnchangedCalled.Load())
	})

	t.Run("subscriber", func(t *testing.T) {
		storage := run(t, monitor.WithBroadcasterStatusChannel(make(chan wdk.CurrentTxStatus, 10)))
		assert.Equal(t, int64(len(events)), storage.ResolveUnchangedCalled.Load())
	})
}

// A valid merkle path on a stream event is forwarded with its computed root; an invalid
// one is dropped and the status is still published.
func TestBroadcastEvents_BroadcasterStatusMerklePath(t *testing.T) {
	t.Parallel()

	const validTxID = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
	txHash, err := chainhash.NewHashFromHex(validTxID)
	require.NoError(t, err)
	path, err := transaction.NewMerklePathFromCoinbaseTxid(txHash, 100)
	require.NoError(t, err)

	logger := logging.NewTestLogger(t)
	rawCh := make(chan wdk.CurrentTxStatus, 10)
	storage := &testabilities.MockStorage{
		ExternalTxStatusResult: func(wdk.BroadcastStatusEvent) *wdk.ExternalTxStatusUpdateResult {
			return &wdk.ExternalTxStatusUpdateResult{Known: true}
		},
	}
	streamer := newFakeStreamer([]wdk.BroadcastStatusEvent{
		{EventID: "e1", TxID: validTxID, Status: "MINED", BlockHeight: 100, MerklePath: path.Hex()},
		{EventID: "e2", TxID: "invalid-path-tx", Status: "MINED", BlockHeight: 100, MerklePath: "zz"},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	daemon, err := monitor.NewDaemon(logger, storage, monitor.DefaultDaemonEventOptions(
		monitor.WithBroadcastEventStream(streamer),
		monitor.WithBroadcasterStatusChannel(rawCh),
	))
	require.NoError(t, err)
	require.NoError(t, daemon.Start(ctx, nil))

	raw := map[string]wdk.CurrentTxStatus{}
	require.Eventually(t, func() bool {
		select {
		case msg := <-rawCh:
			raw[msg.TxID] = msg
		default:
		}
		return len(raw) == 2
	}, 5*time.Second, time.Millisecond)

	cancel()
	require.NoError(t, daemon.Stop(context.Background()))

	valid := raw[validTxID]
	assert.Equal(t, wdk.TxUpdateStatusMined, valid.Status)
	require.NotNil(t, valid.MerklePath)
	assert.Equal(t, uint32(100), valid.MerklePath.BlockHeight)
	// A single-leaf path: the root is the txid itself.
	assert.Equal(t, validTxID, valid.MerkleRoot)

	invalid := raw["invalid-path-tx"]
	assert.Equal(t, wdk.TxUpdateStatusMined, invalid.Status)
	assert.Nil(t, invalid.MerklePath)
	assert.Empty(t, invalid.MerkleRoot)
}
