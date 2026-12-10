package repo_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
	storageentity "github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/history"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/repo"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/dbfixtures"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

// batchSizes covers the default (single-row), a size smaller than the input (several statements)
// and one larger than the input (one statement).
var batchSizes = []int{0, 3, 1000}

func withBatchSize(size int) dbfixtures.DBConfigModifier {
	return func(c *defs.Database) { c.InsertBatchSize = size }
}

func TestUpsertKnownTxs_AllBatchSizesGiveTheSameRows(t *testing.T) {
	var want []knownTxSnapshot
	for _, size := range batchSizes {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			db, cleanup := dbfixtures.TestDatabase(t, withBatchSize(size))
			defer cleanup()
			repos := db.CreateRepositories()
			ctx := t.Context()

			mk := func(i int, status wdk.ProvenTxReqStatus, skip ...wdk.ProvenTxReqStatus) *storageentity.UpsertKnownTx {
				return &storageentity.UpsertKnownTx{
					TxID: fmt.Sprintf("%064x", i), Status: status, RawTx: []byte(fmt.Sprint(i)), SkipForStatuses: skip,
				}
			}
			note := history.NewBuilder().ProcessAction(1)

			// first call inserts 8 rows, the second updates them; one row is guarded by a skip list
			first := make([]*storageentity.UpsertKnownTx, 8)
			for i := range first {
				first[i] = mk(i, wdk.ProvenTxStatusUnsent)
			}
			require.NoError(t, repos.UpsertKnownTxs(ctx, first, note))

			second := make([]*storageentity.UpsertKnownTx, 8)
			for i := range second {
				second[i] = mk(i, wdk.ProvenTxStatusSending)
			}
			require.NoError(t, repos.UpsertKnownTxs(ctx, second, note))

			require.NoError(t, db.DB.Model(&models.KnownTx{}).Where("tx_id = ?", fmt.Sprintf("%064x", 3)).
				Update("status", wdk.ProvenTxStatusCompleted).Error)
			require.NoError(t, repos.UpsertKnownTxs(ctx, []*storageentity.UpsertKnownTx{
				mk(3, wdk.ProvenTxStatusUnsent, wdk.ProvenTxStatusCompleted), mk(4, wdk.ProvenTxStatusUnmined),
			}, note))

			// duplicate tx ids in one call are applied in order
			require.NoError(t, repos.UpsertKnownTxs(ctx, []*storageentity.UpsertKnownTx{
				mk(9, wdk.ProvenTxStatusUnsent), mk(9, wdk.ProvenTxStatusSending),
			}, note))

			var got []knownTxSnapshot
			for i := range 10 {
				if snap, ok := snapshotKnownTx(t, db.DB, fmt.Sprintf("%064x", i)); ok {
					snap.row.CreatedAt, snap.row.UpdatedAt = zeroTime(), zeroTime()
					for j := range snap.notes {
						snap.notes[j].CreatedAt = zeroTime()
					}
					got = append(got, snap)
				}
			}
			require.Len(t, got, 9)
			assert.Equal(t, wdk.ProvenTxStatusCompleted, got[3].row.Status, "guarded row untouched")
			assert.Len(t, got[3].notes, 2, "guarded row got no third note")
			assert.Equal(t, wdk.ProvenTxStatusSending, got[8].row.Status)

			if want == nil {
				want = got
			} else {
				assert.Equal(t, want, got)
			}
		})
	}
}

func TestCreateTransactions_AllBatchSizesGiveTheSameRows(t *testing.T) {
	type dump struct {
		Txs     []models.Transaction
		Outputs []models.Output
		UTXOs   []models.UserUTXO
	}
	var want *dump
	for _, size := range batchSizes {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			f := newBasketFixtureWith(t, withBatchSize(size))
			ctx := t.Context()
			user, err := f.repos.CreateUser(ctx, "batch-tx-user", "s", wdk.DefaultBasketConfiguration())
			require.NoError(t, err)

			newTxs := make([]*storageentity.NewTx, 7)
			for i := range newTxs {
				newTxs[i] = f.newTx(user.ID)
				newTxs[i].Reference = fmt.Sprintf("batch-ref-%d", i)
				newTxs[i].Outputs[0].Change = true
				newTxs[i].Outputs[0].Purpose = wdk.ChangePurpose
				newTxs[i].Outputs[0].ProvidedBy = wdk.ProvidedByStorage
				newTxs[i].UTXOStatus = wdk.UTXOStatusMined
			}
			var txInserts int
			require.NoError(t, f.db.Callback().Create().Before("gorm:create").Register("count_tx_inserts", func(d *gorm.DB) {
				if d.Statement.Table == "bsv_transactions" {
					txInserts++
				}
			}))
			require.NoError(t, f.repos.CreateTransactions(ctx, newTxs))
			wantInserts := map[int]int{0: 7, 3: 3, 1000: 1}[size]
			assert.Equal(t, wantInserts, txInserts, "INSERT statements into bsv_transactions")

			got := &dump{}
			require.NoError(t, f.db.Order("reference").Find(&got.Txs).Error)
			require.NoError(t, f.db.Order("transaction_id, vout").Find(&got.Outputs).Error)
			require.NoError(t, f.db.Order("output_id").Find(&got.UTXOs).Error)
			require.Len(t, got.Txs, 7)
			require.Len(t, got.Outputs, 7)
			require.Len(t, got.UTXOs, 7)
			for i := range got.Txs {
				got.Txs[i].CreatedAt, got.Txs[i].UpdatedAt = zeroTime(), zeroTime()
			}
			for i := range got.Outputs {
				got.Outputs[i].CreatedAt, got.Outputs[i].UpdatedAt = zeroTime(), zeroTime()
			}
			for i := range got.UTXOs {
				got.UTXOs[i].CreatedAt = zeroTime()
			}

			if want == nil {
				want = got
			} else {
				assert.Equal(t, want, got)
			}
		})
	}
}

func zeroTime() time.Time { return time.Time{} }

// The largest accepted batch size must fit the widest batched row (an output) under the lowest
// bind-parameter limit of the supported engines, so a fan-out of that many outputs still inserts.
func TestCreateTransaction_MaxInsertBatchSizeFitsOutputFanOut(t *testing.T) {
	f := newBasketFixtureWith(t, withBatchSize(defs.DBMaxInsertBatchSize))
	ctx := t.Context()
	user, err := f.repos.CreateUser(ctx, "batch-max-user", "s", wdk.DefaultBasketConfiguration())
	require.NoError(t, err)

	newTx := f.newTx(user.ID)
	first := newTx.Outputs[0]
	for vout := uint32(1); vout < defs.DBMaxInsertBatchSize; vout++ {
		out := *first
		out.Vout = vout
		newTx.Outputs = append(newTx.Outputs, &out)
	}
	require.NoError(t, f.repos.CreateTransaction(ctx, newTx))

	var count int64
	require.NoError(t, f.db.Model(&models.Output{}).Where("user_id = ?", user.ID).Count(&count).Error)
	assert.Equal(t, int64(defs.DBMaxInsertBatchSize), count)
}

// With a small batch size the outputs of one transaction are inserted by several statements; they
// must still share created_at, which the sync chunk ordering (created_at DESC, id) relies on.
func TestCreateTransaction_BatchedOutputsShareCreatedAt(t *testing.T) {
	f := newBasketFixtureWith(t, withBatchSize(2))
	ctx := t.Context()
	user, err := f.repos.CreateUser(ctx, "batch-ts-user", "s", wdk.DefaultBasketConfiguration())
	require.NoError(t, err)

	newTx := f.newTx(user.ID)
	first := newTx.Outputs[0]
	for vout := uint32(1); vout < 5; vout++ {
		out := *first
		out.Vout = vout
		newTx.Outputs = append(newTx.Outputs, &out)
	}
	require.NoError(t, f.repos.CreateTransaction(ctx, newTx))

	var outputs []models.Output
	require.NoError(t, f.db.Order("vout").Find(&outputs).Error)
	require.Len(t, outputs, 5)
	for _, o := range outputs {
		assert.True(t, o.CreatedAt.Equal(outputs[0].CreatedAt), "vout %d created_at differs", o.Vout)
	}
}

// Two transactions of one batch sharing a label: the label row is inserted once and linked to both.
func TestCreateTransactions_SharedLabelInOneBatch(t *testing.T) {
	for _, size := range batchSizes {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			f := newBasketFixtureWith(t, withBatchSize(size))
			ctx := t.Context()
			user, err := f.repos.CreateUser(ctx, "batch-label-user", "s", wdk.DefaultBasketConfiguration())
			require.NoError(t, err)

			first, second := f.newTx(user.ID), f.newTx(user.ID)
			first.Labels = []primitives.StringUnder300{"shared", "only-first"}
			second.Labels = []primitives.StringUnder300{"shared", "only-second"}
			require.NoError(t, f.repos.CreateTransactions(ctx, []*storageentity.NewTx{first, second}))

			var labels, links int64
			require.NoError(t, f.db.Model(&models.Label{}).Where("user_id = ?", user.ID).Count(&labels).Error)
			require.NoError(t, f.db.Model(&models.TransactionLabel{}).Where("label_user_id = ?", user.ID).Count(&links).Error)
			assert.Equal(t, int64(3), labels)
			assert.Equal(t, int64(4), links)
		})
	}
}

// seedChangeOutputs commits a funding transaction with n spendable change outputs (each with its
// UTXO row) and returns their output ids in vout order.
func (f *basketFixture) seedChangeOutputs(userID, n int) []uint {
	f.t.Helper()
	funding := f.newTx(userID)
	funding.Status = wdk.TxStatusCompleted
	funding.UTXOStatus = wdk.UTXOStatusMined
	first := funding.Outputs[0]
	first.Change, first.Purpose, first.ProvidedBy = true, wdk.ChangePurpose, wdk.ProvidedByStorage
	for vout := uint32(1); vout < uint32(n); vout++ { //nolint:gosec // n is a small test constant
		out := *first
		out.Vout = vout
		funding.Outputs = append(funding.Outputs, &out)
	}
	require.NoError(f.t, f.repos.CreateTransaction(f.t.Context(), funding))

	var ids []uint
	require.NoError(f.t, f.db.Model(&models.Output{}).
		Joins("JOIN bsv_transactions ON bsv_transactions.id = bsv_outputs.transaction_id").
		Where("bsv_transactions.reference = ?", funding.Reference).
		Order("vout").Pluck("bsv_outputs.id", &ids).Error)
	require.Len(f.t, ids, n)

	return ids
}

// In a batch the transaction rows go out first and each transaction then reserves and claims its
// own inputs; commissions and output tags hang off the multi-row insert.
func TestCreateTransactions_BatchedInputsCommissionAndTags(t *testing.T) {
	for _, size := range batchSizes {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			f := newBasketFixtureWith(t, withBatchSize(size))
			ctx := t.Context()
			user, err := f.repos.CreateUser(ctx, "batch-inputs-user", "s", wdk.DefaultBasketConfiguration())
			require.NoError(t, err)
			inputs := f.seedChangeOutputs(user.ID, 4)

			first, second := f.newTx(user.ID), f.newTx(user.ID)
			first.ReservedOutputIDs, first.SpentOutputIDs = []uint{inputs[0]}, []uint{inputs[1]}
			second.ReservedOutputIDs, second.SpentOutputIDs = []uint{inputs[2]}, []uint{inputs[3]}
			first.Commission = &entity.Commission{Satoshis: 10, KeyOffset: "first", LockingScript: []byte{1}}
			second.Commission = &entity.Commission{Satoshis: 20, KeyOffset: "second", LockingScript: []byte{2}}
			first.Outputs[0].Tags = []string{"shared", "only-first"}
			second.Outputs[0].Tags = []string{"shared", "only-second"}
			require.NoError(t, f.repos.CreateTransactions(ctx, []*storageentity.NewTx{first, second}))

			firstID, secondID := f.transactionID(first.Reference), f.transactionID(second.Reference)

			var utxos []models.UserUTXO
			require.NoError(t, f.db.Where("output_id IN ?", inputs).Order("output_id").Find(&utxos).Error)
			require.Len(t, utxos, 4)
			assert.Equal(t, []*uint{&firstID, nil, &secondID, nil}, []*uint{utxos[0].ReservedByID, utxos[1].ReservedByID, utxos[2].ReservedByID, utxos[3].ReservedByID})

			var spent []models.Output
			require.NoError(t, f.db.Where("id IN ?", inputs).Order("vout").Find(&spent).Error)
			require.Len(t, spent, 4)
			assert.Equal(t, []*uint{nil, &firstID, nil, &secondID}, []*uint{spent[0].SpentBy, spent[1].SpentBy, spent[2].SpentBy, spent[3].SpentBy})
			assert.False(t, spent[1].Spendable)
			assert.False(t, spent[3].Spendable)

			var commissions []models.Commission
			require.NoError(t, f.db.Where("user_id = ?", user.ID).Order("satoshis").Find(&commissions).Error)
			require.Len(t, commissions, 2)
			assert.Equal(t, []uint{firstID, secondID}, []uint{commissions[0].TransactionID, commissions[1].TransactionID})

			var tags, links int64
			require.NoError(t, f.db.Model(&models.Tag{}).Where("user_id = ?", user.ID).Count(&tags).Error)
			require.NoError(t, f.db.Model(&models.OutputTag{}).Where("tag_user_id = ?", user.ID).Count(&links).Error)
			assert.Equal(t, int64(3), tags)
			assert.Equal(t, int64(4), links)
		})
	}
}

// Two transactions of one batch reserving the same UTXO: the second reservation reports contention
// and the whole batch rolls back.
func TestCreateTransactions_BatchedContentionRollsBackTheBatch(t *testing.T) {
	for _, size := range batchSizes {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			f := newBasketFixtureWith(t, withBatchSize(size))
			ctx := t.Context()
			user, err := f.repos.CreateUser(ctx, "batch-contention-user", "s", wdk.DefaultBasketConfiguration())
			require.NoError(t, err)
			inputs := f.seedChangeOutputs(user.ID, 1)

			first, second := f.newTx(user.ID), f.newTx(user.ID)
			first.ReservedOutputIDs = []uint{inputs[0]}
			second.ReservedOutputIDs = []uint{inputs[0]}
			err = f.repos.CreateTransactions(ctx, []*storageentity.NewTx{first, second})
			require.ErrorIs(t, err, repo.ErrUTXOContention)

			var created int64
			require.NoError(t, f.db.Model(&models.Transaction{}).
				Where("reference IN ?", []string{first.Reference, second.Reference}).Count(&created).Error)
			assert.Zero(t, created, "no transaction of the batch is kept")

			var utxo models.UserUTXO
			require.NoError(t, f.db.Where("output_id = ?", inputs[0]).First(&utxo).Error)
			assert.Nil(t, utxo.ReservedByID, "the reservation is rolled back")
		})
	}
}

func (f *basketFixture) transactionID(reference string) uint {
	f.t.Helper()
	var tx models.Transaction
	require.NoError(f.t, f.db.Select("id").Where("reference = ?", reference).First(&tx).Error)
	return tx.ID
}
