package monitor

import (
	"context"
	"log/slog"
	"time"
)

const (
	// broadcastEventsLeaseKey is the lease that decides which instance consumes the
	// broadcaster (Arcade SSE) stream. It differs from every gocron job name
	// (monitor_<task>), so it never contends with a scheduled task.
	broadcastEventsLeaseKey = "monitor_stream_broadcast_events"

	// defaultLeaderLeaseTTL is how long a leader lease lasts without a renewal: how long a
	// crashed leader blocks the takeover at most.
	defaultLeaderLeaseTTL = 30 * time.Second
	// defaultLeaderRenewInterval is how often the leader renews its lease and how often the
	// other instances try to take it.
	defaultLeaderRenewInterval = 10 * time.Second

	// leaseReleaseTimeout bounds the release of leases on shutdown, which runs on a
	// context that is already canceled.
	leaseReleaseTimeout = 5 * time.Second
)

type leaderTimings struct {
	ttl   time.Duration
	renew time.Duration
}

func (t leaderTimings) withDefaults() leaderTimings {
	if t.ttl <= 0 {
		t.ttl = defaultLeaderLeaseTTL
	}
	if t.renew <= 0 {
		t.renew = defaultLeaderRenewInterval
	}
	return t
}

// runBroadcastEvents consumes the broadcaster stream. With a lease locker (several
// instances on one database) only the instance holding the stream lease consumes it:
// every instance receives every event of the wallet's stream, so each one applying it
// would multiply the status writes on the shared database and publish every event once per
// instance. The stream cursor is in the shared key-value store, so the instance that takes
// over resumes where the previous one stopped (replaying events is safe).
func (d *Daemon) runBroadcastEvents(ctx context.Context) {
	if d.leaseLocker == nil {
		d.handleBroadcastEvents(ctx, d.broadcastEventStreamer)
		return
	}
	d.runAsLeader(ctx, broadcastEventsLeaseKey, func(ctx context.Context) {
		d.handleBroadcastEvents(ctx, d.broadcastEventStreamer)
	})
}

// runAsLeader runs work while this instance holds the lease for key, until ctx is done.
// The other instances try to take the lease every renew interval, so when the leader stops
// or loses its lease another one starts the work.
func (d *Daemon) runAsLeader(ctx context.Context, key string, work func(ctx context.Context)) {
	timings := d.leaderTimings.withDefaults()
	for ctx.Err() == nil {
		claimedAt := time.Now()
		acquired, err := d.leaseLocker.TryAcquire(ctx, key, timings.ttl)
		if err != nil && ctx.Err() == nil {
			d.logger.WarnContext(ctx, "Failed to acquire the leader lease", slog.String("lease", key), slog.Any("error", err))
		}
		if acquired {
			d.logger.InfoContext(ctx, "This instance took the leader lease", slog.String("lease", key))
			d.lead(ctx, key, timings, claimedAt, work)
			continue
		}

		select {
		case <-ctx.Done():
		case <-time.After(timings.renew):
		}
	}
}

// lead runs work and renews the lease for key until ctx is done, work returns, or the lease
// is lost. claimedAt is when the claim of the lease started. A renewal that fails on an error
// is retried until half a renew interval before the lease runs out; work is stopped then, even
// if a renewal still hangs, so it does not overlap with the instance that takes the lease next.
// A renewal that finds the lease taken by another instance stops work at once. On return work
// has finished.
func (d *Daemon) lead(ctx context.Context, key string, timings leaderTimings, claimedAt time.Time, work func(ctx context.Context)) {
	workCtx, stopWork := context.WithCancel(ctx)
	defer stopWork()

	done := make(chan struct{})
	go func() {
		defer close(done)
		work(workCtx)
	}()

	ticker := time.NewTicker(timings.renew)
	defer ticker.Stop()

	// The lease runs from the start of the claim, not from when the database answered it.
	safeFor := timings.ttl - timings.renew/2
	stopAt := claimedAt.Add(safeFor)
	expiry := time.NewTimer(time.Until(stopAt))
	defer expiry.Stop()

	for {
		select {
		case <-ctx.Done():
			stopWork()
			<-done
			d.releaseLease(ctx, key)
			return
		case <-done:
			d.releaseLease(ctx, key)
			return
		case <-expiry.C:
			d.logger.ErrorContext(ctx, "Failed to renew the leader lease before it ran out, stopping", slog.String("lease", key))
			stopWork()
			<-done
			return
		case <-ticker.C:
		}

		renewingAt := time.Now()
		renewCtx, cancelRenew := context.WithDeadline(ctx, stopAt)
		renewed, err := d.leaseLocker.TryAcquire(renewCtx, key, timings.ttl)
		cancelRenew()
		switch {
		case err != nil:
			// The next pass stops when ctx is done or the lease is about to run out.
			if ctx.Err() == nil {
				d.logger.WarnContext(ctx, "Failed to renew the leader lease", slog.String("lease", key), slog.Any("error", err))
			}
		case renewed:
			stopAt = renewingAt.Add(safeFor)
			expiry.Reset(time.Until(stopAt))
		default:
			d.logger.WarnContext(ctx, "The leader lease was taken by another instance, stopping", slog.String("lease", key))
			stopWork()
			<-done
			return
		}
	}
}

// releaseLease hands the lease for key over to the other instances at once. It runs when
// ctx may already be canceled, so it uses a short context of its own.
func (d *Daemon) releaseLease(ctx context.Context, key string) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaseReleaseTimeout)
	defer cancel()
	if err := d.leaseLocker.Release(releaseCtx, key); err != nil {
		d.logger.WarnContext(ctx, "Failed to release the leader lease", slog.String("lease", key), slog.Any("error", err))
	}
}
