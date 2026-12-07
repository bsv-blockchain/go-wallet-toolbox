package actionstore_test

import (
	"fmt"
	"testing"

	vectors "github.com/bsv-blockchain/universal-test-vectors/pkg/testabilities"
	"github.com/stretchr/testify/require"

	walletentity "github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/actionstore"
	aero "github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/actionstore/aerospike"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/funder"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/txutils"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestAerospikeFundingAndRecovery(t *testing.T) {
	connect, restart := startAerospike(t)
	policy := funder.NewPolicy(feeModel, 1)
	store := aero.New(connect(), "test", policy)
	ctx := t.Context()
	signed := vectors.GivenTX().WithInput(20000).WithP2PKHOutput(19000).TX()
	seed := func(id uint) {
		source := wdk.OutPoint{TxID: signed.Inputs[0].SourceTXID.String(), Vout: uint32(id - 1)} //nolint:gosec // test ids are small
		require.NoError(t, store.SeedMined(ctx, 1, wdk.BasketNameForChange, source, funder.Candidate{OutputID: id, Satoshis: 20000, EstimatedInputSize: txutils.P2PKHEstimatedInputSize}))
	}
	seed(1)
	seed(2)
	checkFundingContract(t, fixture{
		writer: store, user: 1, other: 2, first: 1, second: 2,
		actionExists: func(user int, ref string) bool {
			_, ok, err := store.ActionStatus(user, ref)
			require.NoError(t, err)
			return ok
		},
	})
	require.NoError(t, store.Abort(ctx, 1, "funded"))
	create := func(ref string, id uint) {
		t.Helper()
		require.NoError(t, store.FundAndSave(ctx, func(actionstore.Fund) (*entity.NewTx, error) {
			basket := wdk.BasketNameForChange
			return &entity.NewTx{
				UserID: 1, Reference: ref, Status: wdk.TxStatusUnsigned, IsOutgoing: true, ReservedOutputIDs: []uint{id}, SpentOutputIDs: []uint{id},
				Outputs: []*entity.NewOutput{{Vout: 0, Satoshis: 19000, Change: true, BasketName: &basket, Type: wdk.OutputTypeP2PKH}},
			}, nil
		}))
	}
	create("park", 1)
	raw := signed.Bytes()
	require.NoError(t, store.Abort(ctx, 1, "park"))
	_, err := store.QueueSigned(ctx, 1, "park", raw)
	require.Error(t, err)
	status, ok, err := store.ActionStatus(1, "park")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, wdk.TxStatusAborted, status)

	create("process", 1)

	id, err := store.QueueSigned(ctx, 1, "process", raw)
	require.NoError(t, err)
	restart()
	store = aero.New(connect(), "test", policy)
	pending, err := store.Pending(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{id}, pending)
	post, err := store.ClaimForBroadcast(ctx, id)
	require.NoError(t, err)
	require.Equal(t, raw, post)
	require.Error(t, store.Abort(ctx, 1, "process"))
	reserveChange := func(ref string, tier wdk.UTXOStatus) error {
		return store.FundAndSave(ctx, func(fund actionstore.Fund) (*entity.NewTx, error) {
			result, fundErr := fund(funder.FundArgs{UserID: 1, Basket: &walletentity.OutputBasket{Name: wdk.BasketNameForChange}, TargetSat: 1000, CurrentTxSize: 44, OutputCount: 1, IncludeSending: tier == wdk.UTXOStatusSending, Constraints: funder.Constraints{Tiers: []wdk.UTXOStatus{tier}}})
			if fundErr != nil {
				return nil, fundErr
			}
			return &entity.NewTx{UserID: 1, Reference: ref, Status: wdk.TxStatusUnsigned, IsOutgoing: true, ReservedOutputIDs: []uint{result.AllocatedUTXOs[0].OutputID}}, nil
		})
	}
	require.NoError(t, reserveChange("child", wdk.UTXOStatusSending))
	for range 2 {
		require.NoError(t, store.ApplyAccepted(ctx, id))
	}
	require.NoError(t, store.Abort(ctx, 1, "child"))
	require.NoError(t, reserveChange("next-child", wdk.UTXOStatusUnproven))
	status, ok, err = store.ActionStatus(1, "process")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, wdk.TxStatusUnproven, status)
	pending, err = store.Pending(ctx)
	require.NoError(t, err)
	require.Empty(t, pending)

	// Only one writer can consume a caller-supplied input. Losers see a
	// storage conflict, including while the winning MRT is still open.
	seed(25)
	start := make(chan struct{})
	results := make(chan error, 8)
	for i := range 8 {
		go func() {
			<-start
			results <- store.FundAndSave(ctx, func(actionstore.Fund) (*entity.NewTx, error) {
				return &entity.NewTx{UserID: 1, Reference: fmt.Sprintf("race-%d", i), Status: wdk.TxStatusUnsigned, IsOutgoing: true, SpentOutputIDs: []uint{25}}, nil
			})
		}()
	}
	close(start)
	var winners int
	for range 8 {
		err := <-results
		if err == nil {
			winners++
		} else {
			require.ErrorIs(t, err, wdk.ErrUTXOContention)
		}
	}
	require.Equal(t, 1, winners)
}
