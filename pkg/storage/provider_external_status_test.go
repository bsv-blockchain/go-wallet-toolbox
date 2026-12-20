package storage_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/fixtures/testusers"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/testservices"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/testutils"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/randomizer"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/testabilities"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// These tests cover applying broadcaster-pushed lifecycle updates (e.g. Arcade SSE events)
// to the storage. The external events must never corrupt the wallet state:
//   - MINED events apply through the same atomic UpdateKnownTxAsMined flow as polling,
//   - REJECTED events are re-verified against the network before any terminal failure
//     (same machinery as the false-double-spend protection for broadcast results).

const (
	externalEventBlockHeight = 2000
	externalEventBlockHash   = "000000000000000001885e0c6c302cbbacf927e1b5cf7884588973e72f8b1234"
	externalNoteWhat         = "externalBroadcastStatus"
	minedStatus              = "MINED"
	rejectedStatus           = "REJECTED"
)

// A MINED event carrying a valid merkle path must complete the transaction
// without any merkle path fetch from the services.
func TestExternalStatusMinedWithMerklePathInEvent(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a broadcast transaction (status unmined):
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: a merkle path for the tx whose root is confirmed for its height:
	merklePath := testutils.MockValidMerklePath(t, txID, externalEventBlockHeight)
	merkleRoot, err := merklePath.ComputeRootHex(&txID)
	require.NoError(t, err)
	given.Provider().BHS().OnMerkleRootVerifyResponse(externalEventBlockHeight, merkleRoot, testabilities.BHSMerkleRootConfirmed)

	// when:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		EventID:     "1000",
		TxID:        txID,
		Status:      minedStatus,
		BlockHash:   externalEventBlockHash,
		BlockHeight: externalEventBlockHeight,
		MerklePath:  merklePath.Hex(),
	}, true)

	// then:
	require.NoError(t, err)
	require.Len(t, result.Synchronized, 1)
	require.Equal(t, txID, result.Synchronized[0].TxID)
	require.Equal(t, wdk.ProvenTxStatusCompleted, result.Synchronized[0].Status)
	require.Equal(t, uint32(externalEventBlockHeight), result.Synchronized[0].BlockHeight)
	require.Equal(t, externalEventBlockHash, result.Synchronized[0].BlockHash)
	require.Equal(t, merkleRoot, result.Synchronized[0].MerkleRoot)
	require.NotNil(t, result.Synchronized[0].MerklePath)

	// and:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusCompleted).
		IsMined()
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).
		WithStatus(wdk.TxStatusCompleted)
}

// A MINED event with an invalid merkle root (not confirmed for the height) must not
// change the stored state.
func TestExternalStatusMinedWithInvalidMerkleRootIsRejected(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and:
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: the root verification reports the root as NOT confirmed:
	merklePath := testutils.MockValidMerklePath(t, txID, externalEventBlockHeight)
	merkleRoot, err := merklePath.ComputeRootHex(&txID)
	require.NoError(t, err)
	given.Provider().BHS().OnMerkleRootVerifyResponse(externalEventBlockHeight, merkleRoot, "INVALID")

	// when:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:        txID,
		Status:      minedStatus,
		BlockHash:   externalEventBlockHash,
		BlockHeight: externalEventBlockHeight,
		MerklePath:  merklePath.Hex(),
	}, true)

	// then:
	require.Error(t, err)

	// and: the tx is still reported as known, with no state change, so the event can be forwarded:
	require.NotNil(t, result)
	require.True(t, result.Known)
	require.Empty(t, result.Synchronized)
	require.NotEmpty(t, result.Reference)

	// and: the stored state is unchanged:
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnmined).
		NotMined()
}

// A MINED event without a merkle path falls back to fetching the proof from the services.
func TestExternalStatusMinedWithoutPathFallsBackToServices(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	givenProvider := given.Provider()
	activeStorage := givenProvider.
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and:
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: the services know the merkle path for the tx:
	givenProvider.ARC().WhenQueryingTx(txID).WillReturnWithMindedTx()

	// when:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: minedStatus,
	}, true)

	// then:
	require.NoError(t, err)
	require.Len(t, result.Synchronized, 1)
	require.Equal(t, wdk.ProvenTxStatusCompleted, result.Synchronized[0].Status)

	// and:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusCompleted).
		IsMined()
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).
		WithStatus(wdk.TxStatusCompleted)
}

// A MINED event without a merkle path whose fallback proof is from a block not on the main
// chain (e.g. one that lost a reorg) leaves the tx unmined for the polling safety net.
func TestExternalStatusMinedWithoutPathIgnoresAFallbackProofOffTheMainChain(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	givenProvider := given.Provider()
	activeStorage := givenProvider.
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and:
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: the services return a proof whose root is not on the main chain:
	givenProvider.ARC().WhenQueryingTx(txID).WillReturnWithMindedTx()
	orphaned := testutils.MockValidMerklePath(t, txID, 2000)
	orphanedRoot, err := orphaned.ComputeRootHex(&txID)
	require.NoError(t, err)
	givenProvider.BHS().OnMerkleRootVerifyResponse(2000, orphanedRoot, "INVALID")

	// when:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: minedStatus,
	}, true)

	// then: nothing is applied
	require.NoError(t, err)
	require.Empty(t, result.Synchronized)

	// and: the tx is still waiting for a proof
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnmined).
		NotMined()
}

// A SEEN_ON_NETWORK event advances an in-flight (sending) transaction to the same
// post-broadcast status broadcastTxs sets after a successful broadcast (unmined),
// and records a history note about the event.
func TestExternalStatusSeenAdvancesSendingToUnmined(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a broadcast that ends up retryable (sending): WoC lags behind, ARC accepts,
	// network status check does not see the tx yet:
	given.Provider().WhatsOnChain().WillRespondWithBroadcast(http.StatusInternalServerError, "unexpected response code 500: Missing inputs")
	given.Provider().WhatsOnChain().WillRespondOnTxStatusNotFound()
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: precondition - the tx is in the sending state:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusSending)

	// when:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		EventID: "2000",
		TxID:    txID,
		Status:  "SEEN_ON_NETWORK",
	}, true)

	// then:
	require.NoError(t, err)
	require.Len(t, result.Synchronized, 1)
	require.Equal(t, wdk.ProvenTxStatusUnmined, result.Synchronized[0].Status)

	// and:
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnmined)
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusUnproven)

	// and: the event is recorded in the tx history:
	// NOTE: the repo applies only the TxID condition when it is set, so filter on "what" in memory.
	notes, err := activeStorage.TxNoteEntity().Read().TxID(txID).Find(t.Context())
	require.NoError(t, err)
	externalNotes := 0
	for _, note := range notes {
		if note.What == externalNoteWhat {
			externalNotes++
			require.EqualValues(t, "SEEN_ON_NETWORK", note.Attributes["status"])
		}
	}
	require.Equal(t, 1, externalNotes)
}

// Arcade models.Status values that mean "broadcaster has the tx" must advance
// sending → unmined so change/fuel UTXOs become fundable (docs/sse.md + models).
func TestExternalStatusArcadeBroadcastedStatusesAdvanceSendingToUnmined(t *testing.T) {
	// Matches arcade/models Status lattice for non-terminal in-flight signals.
	for _, status := range []string{
		"RECEIVED",
		"SENT_TO_NETWORK",
		"ACCEPTED_BY_NETWORK",
		"SEEN_ON_NETWORK",
		"SEEN_MULTIPLE_NODES",
		"SEEN_ON_MULTIPLE_NODES", // legacy docs alias
		"STUMP_PROCESSING",
	} {
		t.Run(status, func(t *testing.T) {
			given, cleanup := testabilities.Given(t)
			defer cleanup()
			activeStorage := given.Provider().
				WithRandomizer(randomizer.NewTestRandomizer()).
				GORM()

			given.Provider().WhatsOnChain().WillRespondWithBroadcast(http.StatusInternalServerError, "unexpected response code 500: Missing inputs")
			given.Provider().WhatsOnChain().WillRespondOnTxStatusNotFound()
			_, signedTx := given.Action(activeStorage).Processed()
			txID := signedTx.TxID().String()

			thenDBState := testabilities.ThenDBState(t, activeStorage)
			thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusSending)

			result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
				EventID: "alias-" + status,
				TxID:    txID,
				Status:  status,
			}, true)
			require.NoError(t, err)
			require.Len(t, result.Synchronized, 1)
			require.Equal(t, wdk.ProvenTxStatusUnmined, result.Synchronized[0].Status)
			thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnmined)
			thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusUnproven)
		})
	}
}

// Arcade docs/sse.md: MINED frames carry blockHash, blockHeight, and merklePath
// (BRC-74 BUMP hex) so push-only clients need not poll for proofs.
func TestExternalStatusMinedSSEFrameWithBUMPCompletesTx(t *testing.T) {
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

	// Shape mirrors Arcade SSE data payload for a live MINED frame.
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		EventID:     "1745870512987654321",
		TxID:        txID,
		Status:      minedStatus,
		BlockHash:   externalEventBlockHash,
		BlockHeight: externalEventBlockHeight,
		MerklePath:  merklePath.Hex(),
	}, true)
	require.NoError(t, err)
	require.Len(t, result.Synchronized, 1)
	require.Equal(t, wdk.ProvenTxStatusCompleted, result.Synchronized[0].Status)
	require.Equal(t, merkleRoot, result.Synchronized[0].MerkleRoot)
	require.NotNil(t, result.Synchronized[0].MerklePath)
	require.Equal(t, merklePath.Hex(), result.Synchronized[0].MerklePath.Hex())

	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusCompleted).
		IsMined()
}

// A RECEIVED event advances an in-flight (sending) transaction exactly like SEEN_*:
// it is the first broadcaster acknowledgement that the tx was accepted.
func TestExternalStatusReceivedAdvancesSendingToUnmined(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a broadcast that ends up retryable (sending): WoC lags behind, ARC accepts,
	// network status check does not see the tx yet:
	given.Provider().WhatsOnChain().WillRespondWithBroadcast(http.StatusInternalServerError, "unexpected response code 500: Missing inputs")
	given.Provider().WhatsOnChain().WillRespondOnTxStatusNotFound()
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: precondition - the tx is in the sending state:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusSending)

	// when:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		EventID: "2100",
		TxID:    txID,
		Status:  "RECEIVED",
	}, true)

	// then:
	require.NoError(t, err)
	require.Len(t, result.Synchronized, 1)
	require.Equal(t, wdk.ProvenTxStatusUnmined, result.Synchronized[0].Status)

	// and:
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnmined)
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusUnproven)
}

// An event with a status string this storage does not understand is a no-op, not an error
// (the external stream may grow new statuses any time).
func TestExternalStatusUnsupportedStatusIsNoOp(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a successfully broadcast transaction (status unmined):
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// when:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: "DOUBLE_SPEND_ATTEMPTED_MAYBE",
	}, true)

	// then:
	require.NoError(t, err)
	require.Empty(t, result.Synchronized)

	// and: the stored state is unchanged:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnmined)
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusUnproven)
}

// A MINED event without a merkle path, where the services do not have the proof either,
// changes nothing - the polling safety net picks the tx up later.
func TestExternalStatusMinedWithoutPathAndNoProofIsLeftToPolling(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	givenProvider := given.Provider()
	activeStorage := givenProvider.
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and:
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: the services know the tx but have no merkle path for it yet:
	givenProvider.ARC().WhenQueryingTx(txID).WillReturnTransactionWithoutMerklePath()

	// when:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: minedStatus,
	}, true)

	// then: no error and no result - nothing was applied:
	require.NoError(t, err)
	require.Empty(t, result.Synchronized)

	// and: the stored state is unchanged:
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnmined).
		NotMined()
}

// A MINED event whose merkle path comes without a block hash must not persist an empty
// block hash on the KnownTx - the event-supplied path is ignored and the proof is taken
// from the services instead.
func TestExternalStatusMinedWithPathButNoBlockHashFallsBackToServices(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	givenProvider := given.Provider()
	activeStorage := givenProvider.
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and:
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: the services know the merkle path for the tx:
	givenProvider.ARC().WhenQueryingTx(txID).WillReturnWithMindedTx()

	// when: the event carries a merkle path but no block hash:
	merklePath := testutils.MockValidMerklePath(t, txID, externalEventBlockHeight)
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:        txID,
		Status:      minedStatus,
		BlockHeight: externalEventBlockHeight,
		MerklePath:  merklePath.Hex(),
	}, true)

	// then: the tx is completed from the services' proof, never with an empty block hash:
	require.NoError(t, err)
	require.Len(t, result.Synchronized, 1)
	require.Equal(t, wdk.ProvenTxStatusCompleted, result.Synchronized[0].Status)
	require.NotEmpty(t, result.Synchronized[0].BlockHash)

	// and:
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusCompleted).
		IsMined()
}

// A SEEN_ON_NETWORK event for a transaction already at (or past) the post-broadcast
// status is a no-op.
func TestExternalStatusSeenAlreadyBroadcastIsNoOp(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a successfully broadcast transaction (status unmined):
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// when:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: "SEEN_ON_MULTIPLE_NODES",
	}, true)

	// then:
	require.NoError(t, err)
	require.Empty(t, result.Synchronized)

	// and: the tx is still reported as known, with its reference, so the raw event can be forwarded:
	require.True(t, result.Known)
	require.NotEmpty(t, result.Reference)

	// and:
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnmined)

	// when: nobody forwards unchanged events:
	result, err = activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: "SEEN_ON_MULTIPLE_NODES",
	}, false)

	// then: the tx is known, but the reference and labels are not looked up:
	require.NoError(t, err)
	require.True(t, result.Known)
	require.Empty(t, result.Synchronized)
	require.Empty(t, result.Reference)
	require.Empty(t, result.Labels)
}

// A REJECTED event for a transaction the network already knows is a false positive
// and must NOT fail the transaction.
func TestExternalStatusRejectedButTxKnownToNetworkIsNotFailed(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a successfully broadcast transaction (status unmined):
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: the network knows the tx:
	given.Provider().WhatsOnChain().WillRespondOnTxStatus(http.StatusOK, testservices.TxStatusExpectation{})

	// when:
	_, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:         txID,
		Status:       rejectedStatus,
		ExtraInfo:    "double spend attempted",
		CompetingTxs: []string{"27a53423aa3e5d5c46bf30be53a9998dd247daf758847f244f82d430be71de6e"},
	}, true)

	// then:
	require.NoError(t, err)

	// and: the tx is NOT failed:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnmined)
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusUnproven)
}

// A REJECTED event with competing transactions, where the network does not know the tx,
// is a confirmed double spend and must go through the existing terminal failure path.
func TestExternalStatusRejectedWithCompetingTxsConfirmedIsFailed(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a successfully broadcast transaction (status unmined):
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: the network does not know the tx:
	given.Provider().WhatsOnChain().WillRespondOnTxStatusNotFound()

	// when:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:         txID,
		Status:       rejectedStatus,
		ExtraInfo:    "double spend attempted",
		CompetingTxs: []string{"27a53423aa3e5d5c46bf30be53a9998dd247daf758847f244f82d430be71de6e"},
	}, true)

	// then:
	require.NoError(t, err)
	require.Len(t, result.Synchronized, 1)
	require.Equal(t, wdk.ProvenTxStatusDoubleSpend, result.Synchronized[0].Status)

	// and:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusDoubleSpend)
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusFailed)
}

// A REJECTED event without competing transactions carries no positive evidence of a
// double spend - even when the network does not (yet) know the tx, it must not be
// terminally failed. It also must not stay in a post-broadcast status (unmined): the
// send_waiting task only scans {unsent, sending}, and the proof-poll timeout never fires
// for a network-absent tx, so leaving it unmined wedges it in-flight forever. The fix
// requeues it for rebroadcast instead.
func TestExternalStatusRejectedWithoutEvidenceIsRequeuedForRebroadcast(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a successfully broadcast transaction (status unmined):
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: the network does not know the tx:
	given.Provider().WhatsOnChain().WillRespondOnTxStatusNotFound()

	// and: its change is spendable by any CreateAction:
	testabilities.ThenDBState(t, activeStorage).
		ChangeUTXOsOfTx(testusers.Alice, txID).
		AllWithStatus(wdk.UTXOStatusUnproven)

	// when:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: rejectedStatus,
	}, true)

	// then: the tx is NOT failed, and is queued where send_waiting will actually retry it:
	require.NoError(t, err)
	require.Len(t, result.Synchronized, 1)
	require.Equal(t, wdk.ProvenTxStatusUnsent, result.Synchronized[0].Status)

	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnsent).
		WithAttempts(0).
		WithRebroadcastAttempts(1).
		WasBroadcast(true)
	// and: the tx and its change are demoted to 'sending', so a non-delayed CreateAction
	// no longer builds on a tx the network rejected:
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusSending)
	thenDBState.ChangeUTXOsOfTx(testusers.Alice, txID).AllWithStatus(wdk.UTXOStatusSending)
}

// A repeated REJECTED event for a tx already requeued (unsent) must be a no-op: the
// fromStatuses guard only demotes post-broadcast in-flight statuses, never a tx that is
// already waiting in the rebroadcast queue.
func TestExternalStatusRejectedWhileAlreadyQueuedIsNoOp(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a successfully broadcast transaction, requeued by a first REJECTED event:
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()
	given.Provider().WhatsOnChain().WillRespondOnTxStatusNotFound()

	_, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: rejectedStatus,
	}, true)
	require.NoError(t, err)

	// when: a second REJECTED event arrives while the tx sits in the queue:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: rejectedStatus,
	}, true)

	// then: nothing changes (no double budget burn):
	require.NoError(t, err)
	require.Empty(t, result.Synchronized)
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnsent).
		WithRebroadcastAttempts(1)
}

// External rejections respect the rebroadcast budget: once MaxRebroadcastAttempts full
// rebroadcast cycles are exhausted, the next unconfirmed REJECTED event fails the tx
// terminally (invalid) instead of looping forever, and the next sync cycle cascades the
// user transaction to failed.
func TestExternalStatusRejectedExhaustsRebroadcastBudget(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	givenProvider := given.Provider()
	cfg := defs.DefaultSynchronizeTxStatuses()
	cfg.MaxRebroadcastAttempts = 1
	activeStorage := givenProvider.
		WithRandomizer(randomizer.NewTestRandomizer()).
		WithSynchronizeTxStatuses(cfg).
		GORM()

	// and: a successfully broadcast transaction:
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()
	givenProvider.WhatsOnChain().WillRespondOnTxStatusNotFound()

	// and: the single budgeted rebroadcast cycle is used up (REJECTED -> requeue -> resend):
	_, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: rejectedStatus,
	}, true)
	require.NoError(t, err)
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnsent).
		WithRebroadcastAttempts(1)

	_, err = activeStorage.SendWaitingTransactions(t.Context(), -time.Minute)
	require.NoError(t, err)
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnmined)

	// when: the rebroadcast is rejected again with the budget exhausted:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: rejectedStatus,
	}, true)

	// then: the tx fails terminally instead of looping:
	require.NoError(t, err)
	require.Len(t, result.Synchronized, 1)
	require.Equal(t, wdk.ProvenTxStatusInvalid, result.Synchronized[0].Status)
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusInvalid).
		WithRebroadcastAttempts(1)

	// and: the next sync cycle cascades the terminal failure to the user transaction:
	_, err = activeStorage.SynchronizeTransactionStatuses(t.Context())
	require.NoError(t, err)
	testabilities.ThenDBState(t, activeStorage).
		HasUserTransactionByTxID(testusers.Alice, txID).
		WithStatus(wdk.TxStatusFailed)
}

// An event for a txid this storage never stored is a no-op (SSE is instance scoped,
// but be defensive).
func TestExternalStatusUnknownTxIDIsNoOp(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// when:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   "27a53423aa3e5d5c46bf30be53a9998dd247daf758847f244f82d430be71de6e",
		Status: minedStatus,
	}, true)

	// then:
	require.NoError(t, err)
	require.False(t, result.Known)
	require.Empty(t, result.Synchronized)
}

// An event for a transaction already in a terminal status is a no-op.
func TestExternalStatusTerminalStatusIsNoOp(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a transaction completed via an external MINED event:
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	merklePath := testutils.MockValidMerklePath(t, txID, externalEventBlockHeight)
	merkleRoot, err := merklePath.ComputeRootHex(&txID)
	require.NoError(t, err)
	given.Provider().BHS().OnMerkleRootVerifyResponse(externalEventBlockHeight, merkleRoot, testabilities.BHSMerkleRootConfirmed)

	_, err = activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:        txID,
		Status:      minedStatus,
		BlockHash:   externalEventBlockHash,
		BlockHeight: externalEventBlockHeight,
		MerklePath:  merklePath.Hex(),
	}, true)
	require.NoError(t, err)

	// when: a late REJECTED event arrives for the completed tx:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:         txID,
		Status:       rejectedStatus,
		CompetingTxs: []string{"27a53423aa3e5d5c46bf30be53a9998dd247daf758847f244f82d430be71de6e"},
	}, true)

	// then:
	require.NoError(t, err)
	require.Empty(t, result.Synchronized)

	// and: the tx is still reported as known, with its reference, so the raw event can be forwarded:
	require.True(t, result.Known)
	require.NotEmpty(t, result.Reference)

	// and: the tx stays completed:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusCompleted).IsMined()
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusCompleted)
}

// Reproduces the TOCTOU race the terminal-failure path must survive: the tx completes
// (MINED) WHILE a REJECTED event is being re-verified against the network - i.e. after
// the handler's initial terminal-status check has already passed. The guarded, atomic
// failure path must then write NOTHING: failing the Transaction or resurrecting its spent
// inputs on a completed tx is the false-double-spend corruption class from 6addd9e.
func TestExternalStatusRejectedRacingCompletionLeavesCompletedTxUntouched(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a successfully broadcast transaction (status unmined):
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: a valid merkle path the racing MINED event will carry:
	merklePath := testutils.MockValidMerklePath(t, txID, externalEventBlockHeight)
	merkleRoot, err := merklePath.ComputeRootHex(&txID)
	require.NoError(t, err)
	given.Provider().BHS().OnMerkleRootVerifyResponse(externalEventBlockHeight, merkleRoot, testabilities.BHSMerkleRootConfirmed)

	// and: the network re-check (confirmDoubleSpends) reports the tx as unknown, and the
	// tx completes concurrently while that re-check is in flight (the responder applies a
	// MINED event before answering - after the REJECTED handler's terminal check passed):
	completedConcurrently := false
	given.Provider().WhatsOnChain().Transport().RegisterResponder(http.MethodPost, `=~txs/status\z`,
		func(req *http.Request) (*http.Response, error) {
			if !completedConcurrently {
				completedConcurrently = true
				_, minedErr := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
					TxID:        txID,
					Status:      minedStatus,
					BlockHash:   externalEventBlockHash,
					BlockHeight: externalEventBlockHeight,
					MerklePath:  merklePath.Hex(),
				}, true)
				require.NoError(t, minedErr)
			}

			var body struct {
				Txids []string `json:"txids"`
			}
			if json.NewDecoder(req.Body).Decode(&body) != nil {
				return httpmock.NewStringResponse(http.StatusBadRequest, "bad request"), nil
			}
			respItems := []map[string]any{}
			for _, txid := range body.Txids {
				respItems = append(respItems, map[string]any{"txid": txid, "error": "unknown"})
			}
			return httpmock.NewJsonResponse(http.StatusOK, respItems)
		})

	// when: the REJECTED event (with double-spend evidence) finishes its verification:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:         txID,
		Status:       rejectedStatus,
		ExtraInfo:    "double spend attempted",
		CompetingTxs: []string{"27a53423aa3e5d5c46bf30be53a9998dd247daf758847f244f82d430be71de6e"},
	}, true)

	// then: the race actually happened and the rejection was swallowed without changes:
	require.True(t, completedConcurrently)
	require.NoError(t, err)
	require.Empty(t, result.Synchronized)

	// and: the completed tx and its UTXO state are untouched:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusCompleted).IsMined()
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusCompleted)
}

// Same race as TestExternalStatusRejectedRacingCompletionLeavesCompletedTxUntouched, but
// for a REJECTED event with no double-spend evidence: the tx completes (MINED) WHILE the
// ServiceError re-check is in flight. The guarded UpdateKnownTxStatus (skip-list) must then
// write NOTHING - pulling a completed tx back to Sending would resurrect it as broadcastable.
func TestExternalStatusRejectedWithoutEvidenceRacingCompletionLeavesCompletedTxUntouched(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a successfully broadcast transaction (status unmined):
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: a valid merkle path the racing MINED event will carry:
	merklePath := testutils.MockValidMerklePath(t, txID, externalEventBlockHeight)
	merkleRoot, err := merklePath.ComputeRootHex(&txID)
	require.NoError(t, err)
	given.Provider().BHS().OnMerkleRootVerifyResponse(externalEventBlockHeight, merkleRoot, testabilities.BHSMerkleRootConfirmed)

	// and: the network re-check (confirmDoubleSpends) reports the tx as unknown, and the
	// tx completes concurrently while that re-check is in flight (the responder applies a
	// MINED event before answering - after the REJECTED handler's terminal check passed):
	completedConcurrently := false
	given.Provider().WhatsOnChain().Transport().RegisterResponder(http.MethodPost, `=~txs/status\z`,
		func(req *http.Request) (*http.Response, error) {
			if !completedConcurrently {
				completedConcurrently = true
				_, minedErr := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
					TxID:        txID,
					Status:      minedStatus,
					BlockHash:   externalEventBlockHash,
					BlockHeight: externalEventBlockHeight,
					MerklePath:  merklePath.Hex(),
				}, true)
				require.NoError(t, minedErr)
			}

			var body struct {
				Txids []string `json:"txids"`
			}
			if json.NewDecoder(req.Body).Decode(&body) != nil {
				return httpmock.NewStringResponse(http.StatusBadRequest, "bad request"), nil
			}
			respItems := []map[string]any{}
			for _, txid := range body.Txids {
				respItems = append(respItems, map[string]any{"txid": txid, "error": "unknown"})
			}
			return httpmock.NewJsonResponse(http.StatusOK, respItems)
		})

	// when: the REJECTED event (without double-spend evidence) finishes its verification:
	result, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: rejectedStatus,
	}, true)

	// then: the race actually happened and the rejection was swallowed without changes:
	require.True(t, completedConcurrently)
	require.NoError(t, err)
	require.Empty(t, result.Synchronized)

	// and: the completed tx and its UTXO state are untouched:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusCompleted).IsMined()
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusCompleted)
}

// GetKeyValue/SetKeyValue expose the key_value table for small instance state
// (e.g. the SSE replay cursor).
func TestKeyValueRoundTrip(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().GORM()

	// when: reading a missing key:
	value, found, err := activeStorage.GetKeyValue(t.Context(), "arcade_sse_last_event_id")

	// then:
	require.NoError(t, err)
	require.False(t, found)
	require.Nil(t, value)

	// when: setting and reading the key back:
	err = activeStorage.SetKeyValue(t.Context(), "arcade_sse_last_event_id", []byte("1749550000000000000"))
	require.NoError(t, err)

	value, found, err = activeStorage.GetKeyValue(t.Context(), "arcade_sse_last_event_id")

	// then:
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []byte("1749550000000000000"), value)

	// when: overwriting the key:
	err = activeStorage.SetKeyValue(t.Context(), "arcade_sse_last_event_id", []byte("1749550000000000001"))
	require.NoError(t, err)

	value, found, err = activeStorage.GetKeyValue(t.Context(), "arcade_sse_last_event_id")

	// then:
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []byte("1749550000000000001"), value)
}
