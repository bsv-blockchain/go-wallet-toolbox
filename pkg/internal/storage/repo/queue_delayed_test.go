package repo_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/dbretry"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/repo"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/dbfixtures"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestQueueDelayedBroadcast(t *testing.T) {
	for _, tc := range []struct {
		name          string
		initial, want wdk.ProvenTxReqStatus
		queue         bool
	}{
		{"first queue", wdk.ProvenTxStatusUnprocessed, wdk.ProvenTxStatusUnsent, true},
		{"already parked", wdk.ProvenTxStatusInvalid, wdk.ProvenTxStatusInvalid, false},
		{"already mined", wdk.ProvenTxStatusCompleted, wdk.ProvenTxStatusCompleted, false},
		{"post in progress", wdk.ProvenTxStatusSending, wdk.ProvenTxStatusSending, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, cleanup := dbfixtures.TestDatabase(t)
			defer cleanup()
			repos := repo.NewSQLRepositories(db.DB, dbretry.NoRetry())
			user, err := repos.CreateUser(ctx, "queue-user", "storage", wdk.DefaultBasketConfiguration())
			require.NoError(t, err)
			txID := "1111111111111111111111111111111111111111111111111111111111111111"
			require.NoError(t, db.DB.Create(&models.KnownTx{TxID: txID, Status: tc.initial}).Error)
			basket := wdk.BasketNameForChange
			require.NoError(t, repos.CreateTransaction(ctx, &entity.NewTx{
				UserID: user.ID, Reference: "queue-ref", Status: wdk.TxStatusUnprocessed, TxID: &txID,
				Outputs: []*entity.NewOutput{{BasketName: &basket, Change: true, Satoshis: 100, Type: wdk.OutputTypeP2PKH}},
			}))
			for range 2 {
				got, queueErr := repos.QueueDelayedBroadcast(ctx, txID)
				require.NoError(t, queueErr)
				require.Equal(t, tc.want, got)
			}
			var known models.KnownTx
			require.NoError(t, db.DB.First(&known, "tx_id = ?", txID).Error)
			require.Equal(t, tc.want, known.Status)
			tx, err := repos.FindTransactionByReference(ctx, user.ID, "queue-ref")
			require.NoError(t, err)
			want := wdk.TxStatusUnprocessed
			if tc.queue {
				want = wdk.TxStatusSending
			}
			require.Equal(t, want, tx.Status)
			var output models.Output
			require.NoError(t, db.DB.First(&output, "transaction_id = ?", tx.ID).Error)
			require.Equal(t, tc.queue, output.Spendable)
			var indexed int64
			require.NoError(t, db.DB.Model(&models.UserUTXO{}).Where("output_id = ? AND utxo_status = ?", output.ID, wdk.UTXOStatusSending).Count(&indexed).Error)
			require.Equal(t, tc.queue, indexed == 1)
		})
	}
}

func TestQueueDelayedBroadcastRollsBackOnIndexError(t *testing.T) {
	db, cleanup := dbfixtures.TestDatabase(t)
	defer cleanup()
	r := repo.NewSQLRepositories(db.DB, dbretry.NoRetry())
	ctx := t.Context()
	user, err := r.CreateUser(ctx, "rollback", "storage", wdk.DefaultBasketConfiguration())
	require.NoError(t, err)
	id := "3333333333333333333333333333333333333333333333333333333333333333"
	require.NoError(t, db.DB.Create(&models.KnownTx{TxID: id, Status: wdk.ProvenTxStatusUnprocessed}).Error)
	require.NoError(t, r.CreateTransaction(ctx, &entity.NewTx{UserID: user.ID, Reference: "rollback", TxID: &id, Status: wdk.TxStatusUnprocessed}))
	injected := errors.New("index write unavailable")
	// The output update comes after both status updates. Fail the operation
	// on the same connection and verify both earlier writes were rolled back.
	const hook = "test:delayed-output-error"
	require.NoError(t, db.DB.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "bsv_outputs" {
			_ = tx.AddError(injected)
		}
	}))
	defer func() { require.NoError(t, db.DB.Callback().Update().Remove(hook)) }()
	_, err = r.QueueDelayedBroadcast(ctx, id)
	require.ErrorIs(t, err, injected)
	row, err := r.FindTransactionByReference(ctx, user.ID, "rollback")
	require.NoError(t, err)
	require.Equal(t, wdk.TxStatusUnprocessed, row.Status)
	var known models.KnownTx
	require.NoError(t, db.DB.First(&known, "tx_id = ?", id).Error)
	require.Equal(t, wdk.ProvenTxStatusUnprocessed, known.Status)
}
