package monitor

import "time"

// SetLeaderTimingsForTest shortens the leader lease TTL and renew interval so tests can
// observe a takeover quickly. It must be called before Start.
func SetLeaderTimingsForTest(d *Daemon, ttl, renew time.Duration) {
	d.leaderTimings = leaderTimings{ttl: ttl, renew: renew}
}

// LeaseHold exposes leaseHold to the tests.
func LeaseHold(interval time.Duration) time.Duration {
	return leaseHold(interval)
}
