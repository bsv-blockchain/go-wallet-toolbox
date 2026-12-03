package aerospike

import (
	"testing"

	as "github.com/bsv-blockchain/aerospike-client-go/v8"
	"github.com/bsv-blockchain/aerospike-client-go/v8/types"
	"github.com/stretchr/testify/require"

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
