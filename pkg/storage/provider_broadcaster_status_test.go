package storage_test

import (
	"testing"

	"github.com/go-softwarelab/common/pkg/to"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/fixtures/testusers"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/testutils"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/randomizer"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/testabilities"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// listedTx returns the ListTransactions entry of txID, failing when it is missing.
func listedTx(t *testing.T, activeStorage *storage.Provider, txID string) wdk.CurrentTxStatus {
	t.Helper()
	result, err := activeStorage.ListTransactions(t.Context(), testusers.Alice.AuthID(), wdk.ListTransactionsArgs{TxIDs: []string{txID}})
	require.NoError(t, err)
	require.Len(t, result.Transactions, 1)
	return result.Transactions[0]
}

func applyExternalStatus(t *testing.T, activeStorage *storage.Provider, ev wdk.BroadcastStatusEvent) {
	t.Helper()
	_, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), ev, false)
	require.NoError(t, err)
}

func TestBroadcasterStatusIsStoredForwardOnly(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a successfully broadcast transaction with no broadcaster status yet:
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()
	require.Empty(t, listedTx(t, activeStorage, txID).BroadcasterStatus)

	// when:
	applyExternalStatus(t, activeStorage, wdk.BroadcastStatusEvent{TxID: txID, Status: wdk.BroadcasterStatusSeenOnNetwork})

	// then: both statuses are reported, each on its own:
	listed := listedTx(t, activeStorage, txID)
	require.Equal(t, wdk.TxUpdateStatusBroadcasted, listed.Status)
	require.Equal(t, wdk.TxUpdateStatusSeenOnNetwork, listed.BroadcasterStatus)

	// when: an older event is replayed, and an unrecognized one arrives:
	applyExternalStatus(t, activeStorage, wdk.BroadcastStatusEvent{TxID: txID, Status: wdk.BroadcasterStatusReceived})
	applyExternalStatus(t, activeStorage, wdk.BroadcastStatusEvent{TxID: txID, Status: "SOMETHING_NEW"})

	// then: the stored broadcaster status does not move:
	require.Equal(t, wdk.TxUpdateStatusSeenOnNetwork, listedTx(t, activeStorage, txID).BroadcasterStatus)
}

func TestBroadcasterStatusMinedThenImmutableThenReorg(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	merklePath := testutils.MockValidMerklePath(t, txID, externalEventBlockHeight)
	merkleRoot, err := merklePath.ComputeRootHex(&txID)
	require.NoError(t, err)
	given.Provider().BHS().OnMerkleRootVerifyResponse(externalEventBlockHeight, merkleRoot, testabilities.BHSMerkleRootConfirmed)

	// when:
	applyExternalStatus(t, activeStorage, wdk.BroadcastStatusEvent{
		TxID:        txID,
		Status:      wdk.BroadcasterStatusMined,
		BlockHash:   externalEventBlockHash,
		BlockHeight: externalEventBlockHeight,
		MerklePath:  merklePath.Hex(),
	})

	// then:
	listed := listedTx(t, activeStorage, txID)
	require.Equal(t, wdk.TxUpdateStatusMined, listed.Status)
	require.Equal(t, wdk.TxUpdateStatusMined, listed.BroadcasterStatus)

	// when: IMMUTABLE arrives for the already completed tx:
	applyExternalStatus(t, activeStorage, wdk.BroadcastStatusEvent{TxID: txID, Status: wdk.BroadcasterStatusImmutable})

	// then: it is stored even though the stored state does not change:
	require.Equal(t, wdk.TxUpdateStatusImmutable, listedTx(t, activeStorage, txID).BroadcasterStatus)

	// when: the block is reorged out:
	require.NoError(t, activeStorage.HandleReorg(t.Context(), []string{externalEventBlockHash}))

	// then: the broadcaster status is cleared, so the re-mined frames can land:
	require.Empty(t, listedTx(t, activeStorage, txID).BroadcasterStatus)
}

func TestBroadcasterStatusClearedOnRequeue(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()
	applyExternalStatus(t, activeStorage, wdk.BroadcastStatusEvent{TxID: txID, Status: wdk.BroadcasterStatusSeenOnNetwork})

	// and: the network does not know the tx:
	given.Provider().WhatsOnChain().WillRespondOnTxStatusNotFound()

	// when: a REJECTED event requeues the tx for rebroadcast:
	applyExternalStatus(t, activeStorage, wdk.BroadcastStatusEvent{TxID: txID, Status: wdk.BroadcasterStatusRejected})

	// then:
	testabilities.ThenDBState(t, activeStorage).HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnsent)
	require.Empty(t, listedTx(t, activeStorage, txID).BroadcasterStatus)
}

func TestListTransactions_StatusFilters(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().GORM()

	// and: two broadcast transactions, one seen on the network:
	_, seenTx := given.Action(activeStorage).Processed()
	_, otherTx := given.Action(activeStorage).WithSatoshisToInternalize(20_000).Processed()
	seenTxID := seenTx.TxID().String()
	require.NotEqual(t, seenTxID, otherTx.TxID().String())
	applyExternalStatus(t, activeStorage, wdk.BroadcastStatusEvent{TxID: seenTxID, Status: wdk.BroadcasterStatusSeenOnNetwork})

	list := func(args wdk.ListTransactionsArgs) *wdk.ListTransactionsResult {
		result, err := activeStorage.ListTransactions(t.Context(), testusers.Alice.AuthID(), args)
		require.NoError(t, err)
		return result
	}

	// and: Alice's other transactions (e.g. the internalized funding) are listed too:
	all := list(wdk.ListTransactionsArgs{Limit: 100}).Transactions
	require.Greater(t, len(all), 2)
	broadcasted := 0
	for _, tx := range all {
		if tx.Status == wdk.TxUpdateStatusBroadcasted {
			broadcasted++
		}
	}

	t.Run("status filter maps to the stored statuses", func(t *testing.T) {
		require.Len(t, list(wdk.ListTransactionsArgs{Status: to.Ptr(wdk.TxUpdateStatusBroadcasted)}).Transactions, broadcasted)
		require.Empty(t, list(wdk.ListTransactionsArgs{Status: to.Ptr(wdk.TxUpdateStatusMined)}).Transactions)
	})

	t.Run("broadcaster status filter", func(t *testing.T) {
		result := list(wdk.ListTransactionsArgs{BroadcasterStatus: to.Ptr(wdk.TxUpdateStatusSeenOnNetwork)})
		require.Len(t, result.Transactions, 1)
		require.Equal(t, seenTxID, result.Transactions[0].TxID)

		require.Empty(t, list(wdk.ListTransactionsArgs{BroadcasterStatus: to.Ptr(wdk.TxUpdateStatusImmutable)}).Transactions)
	})

	t.Run("total counts every match, not the page", func(t *testing.T) {
		result := list(wdk.ListTransactionsArgs{Limit: 1})
		require.Len(t, result.Transactions, 1)
		require.EqualValues(t, len(all), result.TotalTransactions)
	})
}
