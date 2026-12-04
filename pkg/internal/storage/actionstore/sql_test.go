package actionstore_test

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/actionstore"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/dbretry"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/funder"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/repo"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/dbfixtures"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestSQLFundingContract(t *testing.T) {
	db, cleanup := dbfixtures.TestDatabase(t)
	defer cleanup()
	ctx := t.Context()
	repos := repo.NewSQLRepositories(db.DB, dbretry.NoRetry())
	user, err := repos.CreateUser(ctx, "owner", "storage", wdk.DefaultBasketConfiguration())
	require.NoError(t, err)
	other, err := repos.CreateUser(ctx, "other", "storage", wdk.DefaultBasketConfiguration())
	require.NoError(t, err)
	basket := wdk.BasketNameForChange
	seed := &entity.NewTx{UserID: user.ID, Status: wdk.TxStatusCompleted, Reference: "seed", UTXOStatus: wdk.UTXOStatusMined}
	for i := range 2 {
		seed.Outputs = append(seed.Outputs, &entity.NewOutput{Vout: uint32(i), Satoshis: 20000, BasketName: &basket, Change: true, Spendable: true, Type: wdk.OutputTypeP2PKH})
	}
	require.NoError(t, repos.CreateTransaction(ctx, seed))
	var ids []uint
	require.NoError(t, db.DB.Model(&models.UserUTXO{}).Where("user_id = ?", user.ID).Order("output_id").Pluck("output_id", &ids).Error)
	require.Len(t, ids, 2)
	checkFundingContract(t, fixture{
		writer: actionstore.SQL{Repos: repos, Funder: funder.NewSQL(slog.Default(), repos.UTXOs, feeModel, 1)},
		user:   user.ID, other: other.ID, first: ids[0], second: ids[1],
		actionExists: func(user int, ref string) bool {
			var count int64
			require.NoError(t, db.DB.Model(&models.Transaction{}).Where("user_id = ? AND reference = ?", user, ref).Count(&count).Error)
			return count == 1
		},
	})
}
