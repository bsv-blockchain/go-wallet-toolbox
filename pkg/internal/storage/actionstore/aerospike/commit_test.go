package aerospike

import (
	"testing"

	as "github.com/bsv-blockchain/aerospike-client-go/v8"
	"github.com/bsv-blockchain/aerospike-client-go/v8/types"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/txutils"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestResolveCommit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		matches, ok bool
	}{
		{"original attempt is visible", true, true},
		{"no proof of original attempt", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := as.NewTxn()
			tx.SetInDoubt(true)
			attempts := 0
			// Both commit acknowledgements are lost. Reconciliation reads
			// the marker from the original transaction, with the same ID.
			err := resolveCommit(tx, func(attempt *as.Txn) (as.CommitStatus, as.Error) {
				require.Same(t, tx, attempt)
				attempts++
				return as.CommitStatusUnverified, as.ErrTimeout
			}, func(id int64) bool { require.Equal(t, tx.Id(), id); return tc.matches })
			require.Equal(t, 2, attempts)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.NotErrorIs(t, err, wdk.ErrUTXOContention)
			}
		})
	}
}

func TestVerificationConflictIsRetryable(t *testing.T) {
	err := as.NewTxnCommitError(as.CommitErrorVerifyFail, []*as.BatchRecord{{ResultCode: types.MRT_VERSION_MISMATCH}}, nil, nil)
	require.ErrorIs(t, contention(err), wdk.ErrUTXOContention)
}

// create.go types caller and commission outputs as custom. They are not
// spendable change, so building their coin record must not size an input.
func TestNewCoinAcceptsCustomOutputs(t *testing.T) {
	custom := &entity.NewOutput{Vout: 0, Satoshis: 1000, Type: wdk.OutputTypeCustom}
	c, err := newCoin(1, 7, custom)
	require.NoError(t, err)
	require.Equal(t, uint64(1000), c.Satoshis)
	require.Zero(t, c.EstimatedInputSize)
	require.Empty(t, c.Basket)

	basket := wdk.BasketNameForChange
	change := &entity.NewOutput{Vout: 1, Satoshis: 500, Change: true, BasketName: &basket, Type: wdk.OutputTypeP2PKH}
	c, err = newCoin(1, 8, change)
	require.NoError(t, err)
	require.Equal(t, txutils.P2PKHEstimatedInputSize, c.EstimatedInputSize)
	require.Equal(t, basket, c.Basket)
}
