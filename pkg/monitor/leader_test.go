package monitor_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/monitor"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/monitor/internal/testabilities"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// connectedStreamer stays connected until ctx is done and counts how many streams it has
// open and how many it ever opened.
type connectedStreamer struct {
	open   atomic.Int64
	opened atomic.Int64
}

func (s *connectedStreamer) BroadcastStatusEvents(ctx context.Context, _ string, _ func(wdk.BroadcastStatusEvent) error) error {
	s.open.Add(1)
	s.opened.Add(1)
	defer s.open.Add(-1)
	<-ctx.Done()
	return nil
}

// TestTwoDaemons_OnlyTheLeaderConsumesTheBroadcastStream: two daemons on one database each
// get a broadcast stream, but only the one holding the stream lease consumes it; when that
// one stops, the other takes the stream over.
func TestTwoDaemons_OnlyTheLeaderConsumesTheBroadcastStream(t *testing.T) {
	db := newLockTestDB(t)
	logger := logging.NewTestLogger(t)
	ctx := context.Background()

	streamers := []*connectedStreamer{{}, {}}
	daemons := make([]*monitor.Daemon, len(streamers))
	for i, streamer := range streamers {
		daemon, err := monitor.NewDaemonWithGORMLocker(ctx, logger, &testabilities.MockStorage{}, db,
			monitor.WithBroadcastEventStream(streamer))
		require.NoError(t, err)
		monitor.SetLeaderTimingsForTest(daemon, 600*time.Millisecond, 100*time.Millisecond)
		daemons[i] = daemon
		t.Cleanup(func() { _ = daemon.Stop(ctx) })
	}

	for _, daemon := range daemons {
		require.NoError(t, daemon.Start(ctx, map[defs.MonitorTask]defs.TaskConfig{}))
	}

	openStreams := func() int64 { return streamers[0].open.Load() + streamers[1].open.Load() }
	require.Eventually(t, func() bool { return openStreams() == 1 }, 2*time.Second, 10*time.Millisecond,
		"one daemon should open the stream")

	// Several renew intervals later the leader still holds it and the other never opened one.
	time.Sleep(500 * time.Millisecond)
	leader, follower := 0, 1
	if streamers[1].open.Load() == 1 {
		leader, follower = 1, 0
	}
	require.EqualValues(t, 1, streamers[leader].open.Load(), "the leader should keep its stream open")
	require.EqualValues(t, 1, streamers[leader].opened.Load(), "the leader should not reopen its stream")
	require.Zero(t, streamers[follower].opened.Load(), "the other daemon must not consume the stream")

	require.NoError(t, daemons[leader].Stop(ctx))
	require.Zero(t, streamers[leader].open.Load(), "a stopped daemon must close its stream")

	require.Eventually(t, func() bool { return streamers[follower].open.Load() == 1 }, 2*time.Second, 10*time.Millisecond,
		"the other daemon should take the stream over once the leader stops")
}

// TestLeader_StopsTheStreamWhenItCannotRenewTheLease: a leader whose renewals fail or hang
// closes its stream, because another instance may take the lease once it runs out.
func TestLeader_StopsTheStreamWhenItCannotRenewTheLease(t *testing.T) {
	tests := map[string]func(tx *gorm.DB){
		"renewals fail": func(tx *gorm.DB) { _ = tx.AddError(errors.New("database is down")) },
		"renewals hang": func(tx *gorm.DB) {
			<-tx.Statement.Context.Done()
			_ = tx.AddError(tx.Statement.Context.Err())
		},
	}
	for name, breakUpdate := range tests {
		t.Run(name, func(t *testing.T) {
			db := newLockTestDB(t)
			var broken atomic.Bool
			require.NoError(t, db.Callback().Update().Before("gorm:begin_transaction").Register("test:break_update", func(tx *gorm.DB) {
				if broken.Load() {
					breakUpdate(tx)
				}
			}))

			streamer := &connectedStreamer{}
			daemon, err := monitor.NewDaemonWithGORMLocker(t.Context(), logging.NewTestLogger(t), &testabilities.MockStorage{}, db,
				monitor.WithBroadcastEventStream(streamer))
			require.NoError(t, err)
			monitor.SetLeaderTimingsForTest(daemon, 600*time.Millisecond, 100*time.Millisecond)
			startCtx, cancelStart := context.WithCancel(t.Context())
			t.Cleanup(func() {
				broken.Store(false)
				cancelStart()
				_ = daemon.Stop(context.Background())
			})
			require.NoError(t, daemon.Start(startCtx, map[defs.MonitorTask]defs.TaskConfig{}))
			require.Eventually(t, func() bool { return streamer.open.Load() == 1 }, 2*time.Second, 10*time.Millisecond,
				"the daemon should open the stream")

			broken.Store(true)
			require.Eventually(t, func() bool { return streamer.open.Load() == 0 }, 3*time.Second, 10*time.Millisecond,
				"the leader must close the stream once it cannot renew its lease")
		})
	}
}

// TestTwoDaemons_JobRunsOncePerIntervalAcrossInstances: two daemons whose timers fire half an
// interval apart. The lease is kept until the owner's next tick, so only the daemon that ran
// the job first runs it; the other's ticks are skipped instead of running the job a second
// time in each interval.
func TestTwoDaemons_JobRunsOncePerIntervalAcrossInstances(t *testing.T) {
	db := newLockTestDB(t)
	logger := logging.NewTestLogger(t)
	ctx := context.Background()

	storageA := &testabilities.MockStorage{}
	storageB := &testabilities.MockStorage{}
	daemonA, err := monitor.NewDaemonWithGORMLocker(ctx, logger, storageA, db)
	require.NoError(t, err)
	daemonB, err := monitor.NewDaemonWithGORMLocker(ctx, logger, storageB, db)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = daemonA.Stop(ctx)
		_ = daemonB.Stop(ctx)
	})

	tasksToStart := map[defs.MonitorTask]defs.TaskConfig{
		defs.SendWaitingMonitorTask: {Enabled: true, IntervalSeconds: 1},
	}

	// A runs at about 1s, 2s and 3s; B's timer fires at about 1.5s and 2.5s.
	require.NoError(t, daemonA.Start(ctx, tasksToStart))
	time.Sleep(500 * time.Millisecond)
	require.NoError(t, daemonB.Start(ctx, tasksToStart))
	time.Sleep(2800 * time.Millisecond)

	require.NoError(t, daemonA.Stop(ctx))
	require.NoError(t, daemonB.Stop(ctx))

	callsA := storageA.SendWaitingTransactionsCalled.Load()
	callsB := storageB.SendWaitingTransactionsCalled.Load()
	t.Logf("send_waiting runs: A=%d B=%d", callsA, callsB)

	require.GreaterOrEqual(t, callsA, int64(2), "the owner should run the job every interval")
	require.Zero(t, callsB, "the other daemon must not run the job while the owner holds it")
}

// stuckStorage has a send_waiting run that ignores its context and lasts until release is
// closed.
type stuckStorage struct {
	*testabilities.MockStorage

	started chan struct{}
	release chan struct{}
}

func (s *stuckStorage) SendWaitingTransactions(context.Context, time.Duration) (*wdk.ProcessActionResult, error) {
	close(s.started)
	<-s.release
	return &wdk.ProcessActionResult{}, nil
}

// TestStop_KeepsTheLeaseOfATaskThatIsStillRunning: when Stop gives up waiting for a task, no
// other instance may take the task's lease while it still runs.
func TestStop_KeepsTheLeaseOfATaskThatIsStillRunning(t *testing.T) {
	db := newLockTestDB(t)
	storage := &stuckStorage{MockStorage: &testabilities.MockStorage{}, started: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { close(storage.release) })

	daemon, err := monitor.NewDaemonWithGORMLocker(t.Context(), logging.NewTestLogger(t), storage, db)
	require.NoError(t, err)
	require.NoError(t, monitor.SetStopTimeoutForTest(daemon, 100*time.Millisecond))
	require.NoError(t, daemon.Start(t.Context(), map[defs.MonitorTask]defs.TaskConfig{
		defs.SendWaitingMonitorTask: {Enabled: true, IntervalSeconds: 60, StartImmediately: true},
	}))
	select {
	case <-storage.started:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the task should start immediately")
	}

	require.Error(t, daemon.Stop(t.Context()), "Stop should report that the task did not finish")

	_, err = newLocker(t, db, "other").Lock(t.Context(), "monitor_send_waiting")
	require.Error(t, err, "another instance must not take the lease of a running task")
}
