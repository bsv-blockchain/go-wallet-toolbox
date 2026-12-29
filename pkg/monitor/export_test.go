package monitor

import (
	"fmt"
	"time"

	"github.com/go-co-op/gocron/v2"
)

// SetLeaderTimingsForTest shortens the leader lease TTL and renew interval so tests can
// observe a takeover quickly. It must be called before Start.
func SetLeaderTimingsForTest(d *Daemon, ttl, renew time.Duration) {
	d.leaderTimings = leaderTimings{ttl: ttl, renew: renew}
}

// LeaseHold exposes leaseHold to the tests.
func LeaseHold(interval time.Duration) time.Duration {
	return leaseHold(interval)
}

// SetStopTimeoutForTest shortens how long Stop waits for running tasks. It must be called
// before Start, on a daemon built with NewDaemonWithGORMLocker.
func SetStopTimeoutForTest(d *Daemon, timeout time.Duration) error {
	scheduler, err := gocron.NewScheduler(gocron.WithDistributedLocker(d.leaseLocker), gocron.WithStopTimeout(timeout))
	if err != nil {
		return fmt.Errorf("failed to create scheduler: %w", err)
	}
	d.scheduler = scheduler
	return nil
}
