package repo_test

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/satoshi"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/dbretry"
	storageentity "github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/repo"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/dbfixtures"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const testBasket = "custom"

type basketFixture struct {
	t       *testing.T
	db      *gorm.DB
	repos   *repo.Repositories
	inserts atomic.Int64
	seq     int
}

func newBasketFixture(t *testing.T) *basketFixture {
	t.Helper()
	return newBasketFixtureWith(t)
}

func newBasketFixtureWith(t *testing.T, modifiers ...dbfixtures.DBConfigModifier) *basketFixture {
	t.Helper()
	db, cleanup := dbfixtures.TestDatabase(t, modifiers...)
	t.Cleanup(cleanup)

	f := &basketFixture{t: t, db: db.DB, repos: repo.NewSQLRepositories(db.DB, dbretry.NoRetry())}
	require.NoError(t, db.DB.Callback().Create().Before("gorm:create").Register("count_basket_inserts", func(d *gorm.DB) {
		if d.Statement.Table == "bsv_output_baskets" {
			f.inserts.Add(1)
		}
	}))

	return f
}

func (f *basketFixture) newTx(userID int) *storageentity.NewTx {
	f.seq++
	name := testBasket
	return &storageentity.NewTx{
		UserID:    userID,
		Status:    wdk.TxStatusUnsigned,
		Reference: fmt.Sprintf("basket-cache-ref-%d", f.seq),
		Version:   1,
		Outputs: []*storageentity.NewOutput{{
			Satoshis:   satoshi.MustFrom(1000),
			BasketName: &name,
			Spendable:  true,
			ProvidedBy: wdk.ProvidedByYou,
			Type:       wdk.OutputTypeP2PKH,
			Purpose:    "test",
			Vout:       0,
		}},
	}
}

func (f *basketFixture) basketExists(userID int) bool {
	var n int64
	require.NoError(f.t, f.db.Unscoped().Model(&models.OutputBasket{}).Where("user_id = ? AND name = ?", userID, testBasket).Count(&n).Error)
	return n == 1
}

func TestBasketCache_SkipsInsertAfterBasketIsKnownCommitted(t *testing.T) {
	f := newBasketFixture(t)
	ctx := t.Context()
	user, err := f.repos.CreateUser(ctx, "basket-cache-user", "s", wdk.DefaultBasketConfiguration())
	require.NoError(t, err)

	base := f.inserts.Load() // creating the user inserts its default baskets
	counts := make([]int64, 0, 5)
	for range 5 {
		require.NoError(t, f.repos.CreateTransaction(ctx, f.newTx(user.ID)))
		counts = append(counts, f.inserts.Load()-base)
	}

	// 1st call inserts the row and, once committed, remembers it; the rest skip the statement.
	assert.Equal(t, []int64{1, 1, 1, 1, 1}, counts)
	assert.True(t, f.basketExists(user.ID))
}

func TestBasketCache_ForgetBasketRecreatesDeletedBasket(t *testing.T) {
	f := newBasketFixture(t)
	ctx := t.Context()
	user, err := f.repos.CreateUser(ctx, "basket-cache-user", "s", wdk.DefaultBasketConfiguration())
	require.NoError(t, err)

	for range 3 {
		require.NoError(t, f.repos.CreateTransaction(ctx, f.newTx(user.ID)))
	}
	before := f.inserts.Load()

	// the basket row is hard-deleted (after its outputs, which reference it); the explicit
	// invalidation makes the next call re-create it
	require.NoError(t, f.db.Unscoped().Where("user_id = ? AND basket_name = ?", user.ID, "custom").Delete(&models.Output{}).Error)
	require.NoError(t, f.db.Unscoped().Where("user_id = ? AND name = ?", user.ID, "custom").Delete(&models.OutputBasket{}).Error)
	f.repos.ForgetBasket(user.ID, "custom")

	require.NoError(t, f.repos.CreateTransaction(ctx, f.newTx(user.ID)))
	assert.Equal(t, before+1, f.inserts.Load())
	assert.True(t, f.basketExists(user.ID))
}

func TestBasketCache_RolledBackInsertIsNotRemembered(t *testing.T) {
	f := newBasketFixture(t)
	ctx := t.Context()
	user, err := f.repos.CreateUser(ctx, "basket-cache-user", "s", wdk.DefaultBasketConfiguration())
	require.NoError(t, err)

	clock := time.Now()
	repo.SetBasketClockForTest(f.repos.Transactions, func() time.Time { return clock })

	// Two creations in ONE outer transaction that stays open longer than the registry TTL: the
	// first inserts the basket, the second sees its own uncommitted row (0 rows). Neither may be
	// remembered, because the transaction rolls back.
	errRollback := assert.AnError
	err = f.db.Transaction(func(tx *gorm.DB) error {
		_, txErr := f.repos.CreateTransactionInTx(ctx, tx, f.newTx(user.ID))
		require.NoError(t, txErr)
		clock = clock.Add(time.Minute)
		_, txErr = f.repos.CreateTransactionInTx(ctx, tx, f.newTx(user.ID))
		require.NoError(t, txErr)
		return errRollback
	})
	require.ErrorIs(t, err, errRollback)
	require.False(t, f.basketExists(user.ID), "rollback removed the basket")

	assert.Zero(t, repo.BasketRegistrySizeForTest(f.repos.Transactions))

	// the next call must insert the basket again instead of trusting a phantom entry
	before := f.inserts.Load()
	require.NoError(t, f.repos.CreateTransaction(ctx, f.newTx(user.ID)))
	assert.Equal(t, before+1, f.inserts.Load())
	assert.True(t, f.basketExists(user.ID))
}

func TestBasketCache_ExpiredEntriesAreDropped(t *testing.T) {
	f := newBasketFixture(t)
	ctx := t.Context()
	clock := time.Now()
	repo.SetBasketClockForTest(f.repos.Transactions, func() time.Time { return clock })

	users := make([]int, 3)
	for i := range users {
		user, err := f.repos.CreateUser(ctx, fmt.Sprintf("basket-cache-user-%d", i), "s", wdk.DefaultBasketConfiguration())
		require.NoError(t, err)
		users[i] = user.ID
		require.NoError(t, f.repos.CreateTransaction(ctx, f.newTx(user.ID)))
	}
	require.Equal(t, 3, repo.BasketRegistrySizeForTest(f.repos.Transactions))

	// past the TTL the next remember sweeps the expired entries, keeping only its own
	clock = clock.Add(time.Minute)
	require.NoError(t, f.repos.CreateTransaction(ctx, f.newTx(users[0])))
	assert.Equal(t, 1, repo.BasketRegistrySizeForTest(f.repos.Transactions))
}

func TestBasketCache_IsPerUser(t *testing.T) {
	f := newBasketFixture(t)
	ctx := t.Context()
	first, err := f.repos.CreateUser(ctx, "basket-cache-user-1", "s", wdk.DefaultBasketConfiguration())
	require.NoError(t, err)
	second, err := f.repos.CreateUser(ctx, "basket-cache-user-2", "s", wdk.DefaultBasketConfiguration())
	require.NoError(t, err)

	for range 3 {
		require.NoError(t, f.repos.CreateTransaction(ctx, f.newTx(first.ID)))
	}
	require.True(t, f.basketExists(first.ID))
	require.False(t, f.basketExists(second.ID))

	// a new user does not inherit the other user's cached basket
	require.NoError(t, f.repos.CreateTransaction(ctx, f.newTx(second.ID)))
	assert.True(t, f.basketExists(second.ID))
}

func TestBasketCache_ConcurrentActionsAreSafe(t *testing.T) {
	f := newBasketFixture(t)
	ctx := t.Context()
	user, err := f.repos.CreateUser(ctx, "basket-cache-user", "s", wdk.DefaultBasketConfiguration())
	require.NoError(t, err)

	txs := make([]*storageentity.NewTx, 8)
	for i := range txs {
		txs[i] = f.newTx(user.ID)
	}
	errs := make(chan error, len(txs))
	for _, nt := range txs {
		go func() { errs <- f.repos.CreateTransaction(ctx, nt) }()
	}
	for range txs {
		require.NoError(t, <-errs)
	}
	assert.True(t, f.basketExists(user.ID))
}
