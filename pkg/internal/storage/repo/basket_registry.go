package repo

import (
	"sync"
	"time"
)

// basketRegistryTTL bounds how long a "this basket exists" fact is trusted. It only matters when a
// basket row is removed behind this process's back (another instance, manual SQL); removals made
// through this process call forget explicitly.
const basketRegistryTTL = 30 * time.Second

type basketKey struct {
	userID int
	name   string
}

// VerifiedBaskets lists the output baskets a transaction ran the guarded basket INSERT for, so
// each of them exists once that transaction has committed. Hand it to RememberBaskets only after
// the commit.
type VerifiedBaskets []basketKey

// basketRegistry remembers output baskets known to exist as COMMITTED rows, so the per-action
// "INSERT ... ON CONFLICT DO NOTHING" can be skipped. It is owned by one repository set (one
// database), never shared between databases, and is safe for concurrent use.
//
// A basket is recorded only after the transaction that ran its guarded INSERT has committed, so a
// rolled-back transaction can never leave a phantom entry, however long it stayed open.
type basketRegistry struct {
	mu      sync.RWMutex
	entries map[basketKey]time.Time // key -> expiry
	// nextSweep is when remember next drops expired entries, so the sweep runs at most once per
	// TTL and the map holds no more than the baskets remembered in roughly the last two TTLs.
	nextSweep time.Time
	now       func() time.Time
	ttl       time.Duration
}

func newBasketRegistry() *basketRegistry {
	return &basketRegistry{
		entries: make(map[basketKey]time.Time),
		now:     time.Now,
		ttl:     basketRegistryTTL,
	}
}

// remember records baskets whose guarded INSERT ran in a transaction that has since committed.
func (r *basketRegistry) remember(baskets VerifiedBaskets) {
	if len(baskets) == 0 {
		return
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !now.Before(r.nextSweep) {
		for k, expiry := range r.entries {
			if !now.Before(expiry) {
				delete(r.entries, k)
			}
		}
		r.nextSweep = now.Add(r.ttl)
	}
	for _, k := range baskets {
		r.entries[k] = now.Add(r.ttl)
	}
}

func (r *basketRegistry) known(userID int, name string) bool {
	r.mu.RLock()
	expiry, ok := r.entries[basketKey{userID, name}]
	r.mu.RUnlock()

	return ok && r.now().Before(expiry)
}

// forget drops one basket; call it whenever a basket row is deleted.
func (r *basketRegistry) forget(userID int, name string) {
	r.mu.Lock()
	delete(r.entries, basketKey{userID, name})
	r.mu.Unlock()
}

// forgetUser drops every basket of a user.
func (r *basketRegistry) forgetUser(userID int) {
	r.mu.Lock()
	for k := range r.entries {
		if k.userID == userID {
			delete(r.entries, k)
		}
	}
	r.mu.Unlock()
}
