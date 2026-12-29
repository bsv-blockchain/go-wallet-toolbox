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
		acquired, err := d.leaseLocker.TryAcquire(ctx, key, timings.ttl)
		if err != nil && ctx.Err() == nil {
			d.logger.WarnContext(ctx, "Failed to acquire the leader lease", slog.String("lease", key), slog.Any("error", err))
		}
		if acquired {
			d.logger.InfoContext(ctx, "This instance took the leader lease", slog.String("lease", key))
			d.lead(ctx, key, timings, work)
			continue
		}

		select {
		case <-ctx.Done():
		case <-time.After(timings.renew):
		}
	}
}

// lead runs work and renews the lease for key until ctx is done, work returns, or the lease
// is lost. A renewal that fails on an error is retried while the lease may still be valid;
// one that finds the lease taken by another instance stops work at once. On return work has
// finished.
func (d *Daemon) lead(ctx context.Context, key string, timings leaderTimings, work func(ctx context.Context)) {
	workCtx, stopWork := context.WithCancel(ctx)
	defer stopWork()

	done := make(chan struct{})
	go func() {
		defer close(done)
		work(workCtx)
	}()

	ticker := time.NewTicker(timings.renew)
	defer ticker.Stop()
	renewedAt := time.Now()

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
		case <-ticker.C:
		}

		renewed, err := d.leaseLocker.TryAcquire(ctx, key, timings.ttl)
		switch {
		case err == nil && renewed:
			renewedAt = time.Now()
			continue
		case err == nil:
			d.logger.WarnContext(ctx, "The leader lease was taken by another instance, stopping", slog.String("lease", key))
		case time.Since(renewedAt) < timings.ttl-timings.renew:
			d.logger.WarnContext(ctx, "Failed to renew the leader lease, will retry", slog.String("lease", key), slog.Any("error", err))
			continue
		default:
			d.logger.ErrorContext(ctx, "Failed to renew the leader lease before it ran out, stopping", slog.String("lease", key), slog.Any("error", err))
		}
		stopWork()
		<-done
		return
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
