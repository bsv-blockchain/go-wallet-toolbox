package monitor_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/dbfixtures"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/monitor"
)

// newLockTestDB opens a *gorm.DB backed by a durable store that two lockers can
// share. Under the default (or TEST_DB_MODE=file) mode it is a file-backed
// SQLite database in t.TempDir(): the monitor fixture's per-connection
// `mode=memory` DB cannot be shared between two lockers, so a real file is
// required. Under TEST_DB_MODE=postgres each test gets its own schema.
func newLockTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	cfg := dbfixtures.DBConfigForTests()
	if cfg.Engine == defs.DBTypePostgres {
		cfg.PostgreSQL.Schema = lockTestSchema(t)
	} else { // SQLite (default or TEST_DB_MODE=file)
		cfg.Engine = defs.DBTypeSQLite
		cfg.SQLite.ConnectionString = "file:" + filepath.Join(t.TempDir(), "monitor_lock.sqlite")
	}

	db, err := database.NewDatabase(cfg, logging.NewTestLogger(t))
	require.NoError(t, err)

	t.Cleanup(func() {
		if cfg.Engine == defs.DBTypePostgres && cfg.PostgreSQL.Schema != "" {
			_ = db.DB.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, cfg.PostgreSQL.Schema)).Error
		}
		_ = db.Close()
	})

	return db.DB
}

func lockTestSchema(t *testing.T) string {
	t.Helper()
	sanitized := regexp.MustCompile(`[^a-z0-9_]+`).ReplaceAllString(strings.ToLower(t.Name()), "_")
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	name := fmt.Sprintf("t_%s_%x", sanitized, suffix)
	if len(name) > 63 {
		name = name[:50] + name[len(name)-13:]
	}
	return name
}

func newLocker(t *testing.T, db *gorm.DB, owner string) *monitor.LeaseLocker {
	t.Helper()
	l, err := monitor.NewLeaseLocker(db, owner, logging.NewTestLogger(t))
	require.NoError(t, err)
	return l
}

// TestLeaseLocker_AcquireAndContend: owner A acquires "job"; owner B (different
// owner, same DB) is refused while A's lease is live.
func TestLeaseLocker_AcquireAndContend(t *testing.T) {
	db := newLockTestDB(t)
	a := newLocker(t, db, "owner-A")
	b := newLocker(t, db, "owner-B")
	ctx := context.Background()

	lockA, err := a.Lock(ctx, "job")
	require.NoError(t, err, "owner A should acquire the free lease")
	require.NotNil(t, lockA)

	_, err = b.Lock(ctx, "job")
	require.Error(t, err, "owner B must be refused while A holds an unexpired lease")
}

// TestLeaseLocker_ReclaimAfterExpiry: A acquires with a 50ms TTL; after it
// expires, B reclaims the lease.
func TestLeaseLocker_ReclaimAfterExpiry(t *testing.T) {
	db := newLockTestDB(t)
	a := newLocker(t, db, "owner-A")
	b := newLocker(t, db, "owner-B")
	a.SetLeaseTTL("job", 50*time.Millisecond)
	b.SetLeaseTTL("job", 50*time.Millisecond)
	ctx := context.Background()

	_, err := a.Lock(ctx, "job")
	require.NoError(t, err, "owner A should acquire the free lease")

	time.Sleep(60 * time.Millisecond)

	_, err = b.Lock(ctx, "job")
	require.NoError(t, err, "owner B should reclaim the lease after it expires")
}

// TestLeaseLocker_UnlockReleases: A acquires then unlocks; B acquires immediately.
func TestLeaseLocker_UnlockReleases(t *testing.T) {
	db := newLockTestDB(t)
	a := newLocker(t, db, "owner-A")
	b := newLocker(t, db, "owner-B")
	ctx := context.Background()

	lockA, err := a.Lock(ctx, "job")
	require.NoError(t, err, "owner A should acquire the free lease")
	require.NoError(t, lockA.Unlock(ctx), "owner A should release its lease")

	_, err = b.Lock(ctx, "job")
	require.NoError(t, err, "owner B should acquire immediately after A releases")
}

// TestLeaseLocker_SameOwnerReacquires: the same owner re-acquires its own live
// lease (gocron never overlaps a single job in one process; the lease only
// guards across processes).
func TestLeaseLocker_SameOwnerReacquires(t *testing.T) {
	db := newLockTestDB(t)
	a := newLocker(t, db, "owner-A")
	ctx := context.Background()

	_, err := a.Lock(ctx, "job")
	require.NoError(t, err, "owner A should acquire the free lease")

	_, err = a.Lock(ctx, "job")
	require.NoError(t, err, "owner A should re-acquire its own live lease without unlocking")
}

// TestLeaseLocker_UnlockKeepsTheLeaseForTheHold: after a run, the lease is kept until the
// start of the run plus the job's hold, so another owner is refused until then.
func TestLeaseLocker_UnlockKeepsTheLeaseForTheHold(t *testing.T) {
	tests := map[string]struct {
		hold          time.Duration
		runFor        time.Duration
		otherAcquires bool
	}{
		"no hold releases at the end of the run": {
			hold:          0,
			otherAcquires: true,
		},
		"a hold keeps the lease after the run": {
			hold:          time.Minute,
			otherAcquires: false,
		},
		"a run longer than the hold releases at its end": {
			hold:          20 * time.Millisecond,
			runFor:        40 * time.Millisecond,
			otherAcquires: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db := newLockTestDB(t)
			a := newLocker(t, db, "owner-A")
			b := newLocker(t, db, "owner-B")
			a.SetLeaseHold("job", test.hold)
			ctx := context.Background()

			lockA, err := a.Lock(ctx, "job")
			require.NoError(t, err, "owner A should acquire the free lease")
			time.Sleep(test.runFor)
			require.NoError(t, lockA.Unlock(ctx))

			_, err = b.Lock(ctx, "job")
			if test.otherAcquires {
				require.NoError(t, err, "owner B should acquire the released lease")
			} else {
				require.Error(t, err, "owner B must be refused while A's lease is held")
			}

			_, err = a.Lock(ctx, "job")
			if test.otherAcquires {
				require.Error(t, err, "owner A must be refused once B holds the lease")
			} else {
				require.NoError(t, err, "owner A should renew the lease it holds")
			}
		})
	}
}

// TestLeaseLocker_TryAcquireAndRelease: the non-gocron lease is exclusive, renewable by its
// owner, and free for another owner once released.
func TestLeaseLocker_TryAcquireAndRelease(t *testing.T) {
	db := newLockTestDB(t)
	a := newLocker(t, db, "owner-A")
	b := newLocker(t, db, "owner-B")
	ctx := context.Background()

	acquired, err := a.TryAcquire(ctx, "leader", time.Minute)
	require.NoError(t, err)
	require.True(t, acquired, "owner A should take the free lease")

	acquired, err = b.TryAcquire(ctx, "leader", time.Minute)
	require.NoError(t, err)
	require.False(t, acquired, "owner B must not take a live lease")

	acquired, err = a.TryAcquire(ctx, "leader", time.Minute)
	require.NoError(t, err)
	require.True(t, acquired, "owner A should renew its own lease")

	require.NoError(t, b.Release(ctx, "leader"), "releasing a lease B does not hold is a no-op")
	acquired, err = b.TryAcquire(ctx, "leader", time.Minute)
	require.NoError(t, err)
	require.False(t, acquired, "B's release must not free A's lease")

	require.NoError(t, a.Release(ctx, "leader"))
	acquired, err = b.TryAcquire(ctx, "leader", time.Minute)
	require.NoError(t, err)
	require.True(t, acquired, "owner B should take the lease once A releases it")
}

// TestLeaseLocker_ReleaseAll: every lease of one owner is freed, another owner's are kept.
func TestLeaseLocker_ReleaseAll(t *testing.T) {
	db := newLockTestDB(t)
	a := newLocker(t, db, "owner-A")
	b := newLocker(t, db, "owner-B")
	c := newLocker(t, db, "owner-C")
	a.SetLeaseHold("job-1", time.Minute)
	ctx := context.Background()

	lock, err := a.Lock(ctx, "job-1")
	require.NoError(t, err)
	require.NoError(t, lock.Unlock(ctx), "job-1 stays held for the hold")
	_, err = a.TryAcquire(ctx, "job-2", time.Minute)
	require.NoError(t, err)
	_, err = b.TryAcquire(ctx, "job-3", time.Minute)
	require.NoError(t, err)

	require.NoError(t, a.ReleaseAll(ctx))

	for _, key := range []string{"job-1", "job-2"} {
		acquired, acquireErr := c.TryAcquire(ctx, key, time.Minute)
		require.NoError(t, acquireErr)
		require.Truef(t, acquired, "%s should be free after A released all its leases", key)
	}
	acquired, err := c.TryAcquire(ctx, "job-3", time.Minute)
	require.NoError(t, err)
	require.False(t, acquired, "B's lease must be kept")
}

// TestLeaseHold: a job's lease outlasts the owner's next tick by a margin of a tenth of the
// interval, at most 5s, so an instance ticking a few milliseconds before the owner does not
// take the job over.
func TestLeaseHold(t *testing.T) {
	tests := map[string]struct {
		interval time.Duration
		want     time.Duration
	}{
		"one second":  {interval: time.Second, want: 1100 * time.Millisecond},
		"one minute":  {interval: time.Minute, want: time.Minute + 5*time.Second},
		"ten minutes": {interval: 10 * time.Minute, want: 10*time.Minute + 5*time.Second},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, test.want, monitor.LeaseHold(test.interval))
		})
	}
}
