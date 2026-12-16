package storage_test

import (
	"testing"

	"github.com/go-softwarelab/common/pkg/to"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/fixtures/testusers"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/randomizer"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/testabilities"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

func TestListTransactions_HappyPath(t *testing.T) {
	// Given:
	ctx := t.Context()
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	activeStorage := given.Provider().GORM()

	// and:
	given.Action(activeStorage).Processed()

	// When:
	args := wdk.ListTransactionsArgs{
		Limit:  10,
		Offset: 0,
	}
	result, err := activeStorage.ListTransactions(ctx, testusers.Alice.AuthID(), args)

	// Then:
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.GreaterOrEqual(t, int(result.TotalTransactions), 1) //nolint:gosec // test assertion, TotalTransactions fits in int
}

func TestListTransactions_InvalidAuth(t *testing.T) {
	// Given:
	ctx := t.Context()
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	activeStorage := given.Provider().GORM()
	args := wdk.ListTransactionsArgs{
		Limit:  10,
		Offset: 0,
	}

	// When:
	_, err := activeStorage.ListTransactions(ctx, wdk.AuthID{UserID: nil}, args)

	// Then:
	require.ErrorIs(t, err, storage.ErrAuthorization)
}

func TestListTransactions_EmptyResult(t *testing.T) {
	// Given:
	ctx := t.Context()
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	activeStorage := given.Provider().GORM()

	// When:
	args := wdk.ListTransactionsArgs{
		Limit:  10,
		Offset: 0,
	}
	result, err := activeStorage.ListTransactions(ctx, testusers.Alice.AuthID(), args)

	// Then:
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, primitives.PositiveInteger(0), result.TotalTransactions)
	assert.Empty(t, result.Transactions)
}

func TestListTransactions_FilterByTxID(t *testing.T) {
	// Given:
	ctx := t.Context()
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	activeStorage := given.Provider().GORM()

	// Create actions
	_, ownedTx := given.Action(activeStorage).Processed()
	given.Action(activeStorage).WithSatoshisToInternalize(50000).Processed()

	txID := ownedTx.TxID().String()

	// When: filter by specific txID
	args := wdk.ListTransactionsArgs{
		Limit:  10,
		Offset: 0,
		TxIDs:  []string{txID},
	}
	result, err := activeStorage.ListTransactions(ctx, testusers.Alice.AuthID(), args)

	// Then:
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, primitives.PositiveInteger(1), result.TotalTransactions)
	assert.Len(t, result.Transactions, 1)
	assert.Equal(t, txID, result.Transactions[0].TxID)
}

func TestListTransactions_FilterByLabels(t *testing.T) {
	// Given:
	ctx := t.Context()
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	activeStorage := given.Provider().GORM()

	// Create actions with labels
	label1 := "label-1"
	label2 := "label-2"
	given.Action(activeStorage).WithLabels(label1).WithSatoshisToInternalize(100001).Processed()
	given.Action(activeStorage).WithLabels(label1, label2).WithSatoshisToInternalize(100002).Processed()
	given.Action(activeStorage).WithSatoshisToInternalize(100003).Processed() // No labels

	// When: filter by label1 (ANY)
	args := wdk.ListTransactionsArgs{
		Limit:  10,
		Offset: 0,
		Labels: []string{label1},
	}
	result, err := activeStorage.ListTransactions(ctx, testusers.Alice.AuthID(), args)

	// Then:
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.GreaterOrEqual(t, int(result.TotalTransactions), 2) //nolint:gosec // test assertion, TotalTransactions fits in int
}

// TestListTransactions_AbortedTxReportedAsTerminal proves ListTransactions reports
// an aborted tx as terminal (Aborted), not Waiting, even though its underlying KnownTx
// row is left in a non-terminal ProvenTxReq status ('nosend'). AbortAction only flips
// the Transaction to 'aborted'; it never touches the (possibly shared) KnownTx row, so
// a tx created via ProcessAction(IsNoSend:true) and then aborted keeps KnownTx at
// 'nosend'. Without the standardized-status override in ListTransactions, this case
// would fall through to the base KnownTx-derived status (nosend -> Waiting) - reporting
// a dead, input-released tx as still in-flight. Aborted is reported as its own
// standardized status, distinct from Failed: unlike a broadcast rejection, an aborted
// tx was never sent to the network, so callers polling ListTransactions for idempotency
// can tell it's safe to rebuild and retry from scratch.
func TestListTransactions_AbortedTxReportedAsTerminal(t *testing.T) {
	// Given:
	ctx := t.Context()
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	activeStorage := given.Provider().WithRandomizer(randomizer.NewTestRandomizer()).GORM()

	// and: a tx created with IsNoSend:true (real TxID + KnownTx status 'nosend')
	createResult, signedTx := given.Action(activeStorage).Created()
	txID := signedTx.TxID().String()
	_, err := activeStorage.ProcessAction(ctx, testusers.Alice.AuthID(), wdk.ProcessActionArgs{
		IsNewTx:   true,
		IsNoSend:  true,
		Reference: to.Ptr(createResult.Reference),
		TxID:      to.Ptr(primitives.TXIDHexString(txID)),
		RawTx:     signedTx.Bytes(),
		SendWith:  []primitives.TXIDHexString{},
	})
	require.NoError(t, err)

	// and: confirm the pre-abort KnownTx status really is 'nosend', so the post-list
	// assertion below pins the exact value rather than an assumption
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusNoSend)

	// and: abort it - 'nosend' is abortable, and abort does not touch KnownTx
	_, err = activeStorage.AbortAction(ctx, testusers.Alice.AuthID(), wdk.AbortActionArgs{
		Reference: primitives.Base64String(createResult.Reference),
	})
	require.NoError(t, err)

	testabilities.ThenDBState(t, activeStorage).
		HasUserTransactionByReference(testusers.Alice, createResult.Reference).
		WithStatus(wdk.TxStatusAborted)

	// When:
	args := wdk.ListTransactionsArgs{
		Limit:  10,
		Offset: 0,
		TxIDs:  []string{txID},
	}
	result, err := activeStorage.ListTransactions(ctx, testusers.Alice.AuthID(), args)

	// Then: reported as terminal (Aborted), NOT Waiting or Failed, despite the KnownTx
	// row still sitting at the non-terminal 'nosend' status
	require.NoError(t, err)
	require.Len(t, result.Transactions, 1)
	assert.Equal(t, txID, result.Transactions[0].TxID)
	assert.Equal(t, wdk.TxUpdateStatusAborted, result.Transactions[0].Status)
}

// TestListTransactions_AbortedBeforeSigningIsReported covers the abort that happens
// before a transaction is ever signed - the case the standardized-status override alone
// does not reach.
//
// ListTransactions is driven by KnownTx, and a KnownTx row only appears once the
// transaction is signed and spent. Aborting straight after CreateAction therefore leaves
// nothing for that query to return, so the action used to vanish from the result set
// entirely. For a caller polling ListTransactions for idempotency that is the worst
// possible answer: absent is indistinguishable from never-created, yet the two require
// opposite responses - an aborted action has had its inputs released and must be rebuilt.
func TestListTransactions_AbortedBeforeSigningIsReported(t *testing.T) {
	// Given:
	ctx := t.Context()
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	activeStorage := given.Provider().WithRandomizer(randomizer.NewTestRandomizer()).GORM()

	// and: a transaction created but never processed, so no KnownTx row exists for it
	createResult, _ := given.Action(activeStorage).Created()

	// and: aborted while still unsigned
	_, err := activeStorage.AbortAction(ctx, testusers.Alice.AuthID(), wdk.AbortActionArgs{
		Reference: primitives.Base64String(createResult.Reference),
	})
	require.NoError(t, err)

	testabilities.ThenDBState(t, activeStorage).
		HasUserTransactionByReference(testusers.Alice, createResult.Reference).
		WithStatus(wdk.TxStatusAborted)

	// When:
	result, err := activeStorage.ListTransactions(ctx, testusers.Alice.AuthID(), wdk.ListTransactionsArgs{
		Limit:  50,
		Offset: 0,
	})

	// Then: the aborted action is present and reported as Aborted, matched on Reference
	// because no TxID was ever assigned to it.
	require.NoError(t, err)

	var aborted *wdk.CurrentTxStatus
	for i := range result.Transactions {
		if result.Transactions[i].Reference == createResult.Reference {
			aborted = &result.Transactions[i]
			break
		}
	}
	require.NotNil(t, aborted, "aborted tx must be reported, not silently omitted")
	assert.Equal(t, wdk.TxUpdateStatusAborted, aborted.Status)
	assert.Empty(t, aborted.TxID, "no TxID is assigned before signing")
}

// TestListTransactions_FailedAndAbortedAreDistinguishable pins the distinction the
// status exists for. Both are terminal, but only one is retryable: an aborted
// transaction was never broadcast and its inputs are released, so it is safe to rebuild
// from scratch, whereas a failed one was rejected by the network. Collapsing them onto a
// single status would leave callers unable to decide between retrying and giving up.
func TestListTransactions_FailedAndAbortedAreDistinguishable(t *testing.T) {
	tests := map[string]struct {
		status     wdk.TxStatus
		wantStatus wdk.StandardizedTxStatus
	}{
		"aborted is reported as aborted": {
			status:     wdk.TxStatusAborted,
			wantStatus: wdk.TxUpdateStatusAborted,
		},
		"failed is reported as failed": {
			status:     wdk.TxStatusFailed,
			wantStatus: wdk.TxUpdateStatusFailed,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// Given:
			ctx := t.Context()
			given, cleanup := testabilities.Given(t)
			defer cleanup()

			activeStorage := given.Provider().WithRandomizer(randomizer.NewTestRandomizer()).GORM()

			createResult, _ := given.Action(activeStorage).Created()

			// and: driven into the terminal status under test
			userTxs, err := activeStorage.TransactionEntity().Read().
				Reference().Equals(createResult.Reference).Find(ctx)
			require.NoError(t, err)
			require.Len(t, userTxs, 1)

			require.NoError(t, activeStorage.TransactionEntity().Update(ctx, &entity.TransactionUpdateSpecification{
				ID:     userTxs[0].ID,
				Status: to.Ptr(tt.status),
			}))

			// When:
			result, err := activeStorage.ListTransactions(ctx, testusers.Alice.AuthID(), wdk.ListTransactionsArgs{
				Limit:  50,
				Offset: 0,
			})

			// Then:
			require.NoError(t, err)

			var found *wdk.CurrentTxStatus
			for i := range result.Transactions {
				if result.Transactions[i].Reference == createResult.Reference {
					found = &result.Transactions[i]
					break
				}
			}
			require.NotNil(t, found, "terminal tx must be reported")
			assert.Equal(t, tt.wantStatus, found.Status)
		})
	}
}

// TestListTransactionsStatusFilterMatchesReportedStatus pins that the Status filter
// selects on the status ListTransactions reports. A failed or aborted Transaction is
// reported with that local status whatever its KnownTx status is, so filtering on it
// must find the transaction, and filtering on its KnownTx-derived status must not.
func TestListTransactionsStatusFilterMatchesReportedStatus(t *testing.T) {
	// given:
	ctx := t.Context()
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	activeStorage := given.Provider().WithRandomizer(randomizer.NewTestRandomizer()).GORM()

	// and: a signed nosend tx, aborted, so it has a KnownTx row:
	createResult, signedTx := given.Action(activeStorage).Created()
	abortedTxID := signedTx.TxID().String()
	_, err := activeStorage.ProcessAction(ctx, testusers.Alice.AuthID(), wdk.ProcessActionArgs{
		IsNewTx:   true,
		IsNoSend:  true,
		Reference: to.Ptr(createResult.Reference),
		TxID:      to.Ptr(primitives.TXIDHexString(abortedTxID)),
		RawTx:     signedTx.Bytes(),
		SendWith:  []primitives.TXIDHexString{},
	})
	require.NoError(t, err)
	_, err = activeStorage.AbortAction(ctx, testusers.Alice.AuthID(), wdk.AbortActionArgs{
		Reference: primitives.Base64String(createResult.Reference),
	})
	require.NoError(t, err)
	knownTxs, err := activeStorage.KnownTxEntity().Read().TxID(abortedTxID).Find(ctx)
	require.NoError(t, err)
	require.Len(t, knownTxs, 1)
	knownTxStatus := knownTxs[0].Status.ToStandardizedStatus()
	require.NotEqual(t, wdk.TxUpdateStatusAborted, knownTxStatus)

	// and: a tx aborted before it was ever signed, so it has no KnownTx row:
	unsignedResult, _ := given.Action(activeStorage).WithSatoshisToInternalize(20_000).Created()
	_, err = activeStorage.AbortAction(ctx, testusers.Alice.AuthID(), wdk.AbortActionArgs{
		Reference: primitives.Base64String(unsignedResult.Reference),
	})
	require.NoError(t, err)

	// and: a broadcast tx:
	_, broadcastTx := given.Action(activeStorage).WithSatoshisToInternalize(30_000).Processed()

	list := func(status wdk.StandardizedTxStatus) *wdk.ListTransactionsResult {
		result, listErr := activeStorage.ListTransactions(ctx, testusers.Alice.AuthID(), wdk.ListTransactionsArgs{
			Limit:  100,
			Status: to.Ptr(status),
		})
		require.NoError(t, listErr)
		for _, tx := range result.Transactions {
			assert.Equal(t, status, tx.Status, "every listed tx must have the filtered status")
		}
		assert.EqualValues(t, len(result.Transactions), result.TotalTransactions)
		return result
	}

	// when:
	aborted := list(wdk.TxUpdateStatusAborted)

	// then: both aborted txs are found, the one with a KnownTx row and the one without:
	require.Len(t, aborted.Transactions, 2)
	references := []string{aborted.Transactions[0].Reference, aborted.Transactions[1].Reference}
	assert.ElementsMatch(t, []string{createResult.Reference, unsignedResult.Reference}, references)

	// and: the aborted tx is not listed under its KnownTx-derived status:
	for _, tx := range list(knownTxStatus).Transactions {
		assert.NotEqual(t, abortedTxID, tx.TxID)
	}

	// and: the other filters still select on the KnownTx status:
	broadcasted := list(wdk.TxUpdateStatusBroadcasted).Transactions
	broadcastedTxIDs := make([]string, 0, len(broadcasted))
	for _, tx := range broadcasted {
		broadcastedTxIDs = append(broadcastedTxIDs, tx.TxID)
	}
	assert.Contains(t, broadcastedTxIDs, broadcastTx.TxID().String())
	assert.NotContains(t, broadcastedTxIDs, abortedTxID)
	assert.Empty(t, list(wdk.TxUpdateStatusFailed).Transactions)
}
