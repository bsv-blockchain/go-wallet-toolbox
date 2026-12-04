package actionstore_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	walletentity "github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/actionstore"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/funder"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

var feeModel = defs.FeeModel{Type: defs.SatPerKB, Value: 1}

type fixture struct {
	writer        actionstore.Writer
	user, other   int
	first, second uint
	actionExists  func(int, string) bool
}

// The seed consists of two equally sized mined change outputs. Reading back by
// wallet and reference exercises durable state across independent operations.
func checkFundingContract(t *testing.T, f fixture) {
	t.Helper()
	ctx := t.Context()
	save := func(user int, reference string, ids []uint) error {
		return f.writer.FundAndSave(ctx, func(actionstore.Fund) (*entity.NewTx, error) {
			return &entity.NewTx{UserID: user, Reference: reference, Status: wdk.TxStatusUnsigned, IsOutgoing: true, ReservedOutputIDs: ids, SpentOutputIDs: ids}, nil
		})
	}
	require.Error(t, save(f.other, "other", []uint{f.first}))
	require.False(t, f.actionExists(f.other, "other"))
	require.Error(t, save(f.user, "partial", []uint{f.first, f.second + 1000}))
	require.False(t, f.actionExists(f.user, "partial"))

	fundingRequest := funder.FundArgs{UserID: f.user, Basket: &walletentity.OutputBasket{Name: wdk.BasketNameForChange}, TargetSat: 30000, CurrentTxSize: 44, OutputCount: 1}
	buildErr := errors.New("action assembly failed")
	require.ErrorIs(t, f.writer.FundAndSave(ctx, func(fund actionstore.Fund) (*entity.NewTx, error) {
		_, err := fund(fundingRequest)
		if err != nil {
			return nil, err
		}
		return nil, buildErr
	}), buildErr)

	require.NoError(t, f.writer.FundAndSave(ctx, func(fund actionstore.Fund) (*entity.NewTx, error) {
		result, err := fund(fundingRequest)
		if err != nil {
			return nil, err
		}
		var ids []uint
		for _, coin := range result.AllocatedUTXOs {
			ids = append(ids, coin.OutputID)
		}
		require.ElementsMatch(t, []uint{f.first, f.second}, ids)
		// create.go types caller and commission outputs as custom, so every
		// backend has to accept them alongside change.
		custom := &entity.NewOutput{Vout: 0, Satoshis: 1000, Type: wdk.OutputTypeCustom}
		return &entity.NewTx{UserID: f.user, Reference: "funded", Status: wdk.TxStatusUnsigned, IsOutgoing: true, ReservedOutputIDs: ids, SpentOutputIDs: ids, Outputs: []*entity.NewOutput{custom}}, nil
	}))
	require.True(t, f.actionExists(f.user, "funded"))
	require.False(t, f.actionExists(f.other, "funded"))
	require.Error(t, save(f.user, "duplicate", []uint{f.first}))
	require.False(t, f.actionExists(f.user, "duplicate"))
	err := f.writer.FundAndSave(ctx, func(fund actionstore.Fund) (*entity.NewTx, error) {
		_, err := fund(fundingRequest)
		return nil, err
	})
	require.ErrorIs(t, err, wdk.ErrNotEnoughFunds)
}
