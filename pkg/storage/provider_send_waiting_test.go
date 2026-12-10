package storage_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/go-softwarelab/common/pkg/to"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/fixtures/testusers"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/randomizer"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/testabilities"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

func TestSendWaitingTransactions(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and:
	_, signedTx := given.Action(activeStorage).
		WithDelayedBroadcast().
		WillFailOnBroadcast().
		Processed()
	txID := signedTx.TxID().String()

	// and, make sure testabilities are set up correctly:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusSending)

	// when:
	given.Provider().ARC().WhenQueryingTx(txID).WillReturnTransactionWithoutMerklePath()
	_, err := activeStorage.SendWaitingTransactions(t.Context(), -time.Minute) // NOTE: using negative aged limit to ensure all waiting transactions are sent

	// then:
	require.NoError(t, err)

	// and db state:
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnmined)
}

func TestSendWaitingTransactions_Empty(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// when:
	_, err := activeStorage.SendWaitingTransactions(t.Context(), -time.Minute) // NOTE: using negative aged limit to ensure all waiting transactions are sent

	// then:
	require.NoError(t, err)
}

func TestSendWaitingTransactions_MinTransactionAge(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and:
	_, signedTx := given.Action(activeStorage).
		WithDelayedBroadcast().
		WillFailOnBroadcast().
		Processed()
	txID := signedTx.TxID().String()

	// and:
	const minTransactionAge = 5 * time.Minute

	// when:
	given.Provider().ARC().WhenQueryingTx(txID).WillReturnTransactionWithoutMerklePath()
	_, err := activeStorage.SendWaitingTransactions(t.Context(), minTransactionAge)

	// then:
	require.NoError(t, err)

	// and db state:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusSending) // The transaction should still be in sending status
}

func TestSendWaitingTransactions_SeveralFailures(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and:
	_, signedTx := given.Action(activeStorage).
		WithDelayedBroadcast().
		WillFailOnBroadcast().
		Processed()
	txID := signedTx.TxID().String()

	// and:
	const tries = 3

	for range tries {
		// when:
		result, err := activeStorage.SendWaitingTransactions(t.Context(), -time.Minute)

		// then: a soft (service-error) failure is NOT a hard error, but the assembled
		// result is now returned (previously SendWaitingTransactions always returned nil, nil).
		require.NoError(t, err)
		require.NotNil(t, result, "SendWaitingTransactions must return the assembled result, not nil")
		require.Len(t, result.NotDelayedResults, 1)
		assert.Equal(t, txID, string(result.NotDelayedResults[0].TxID))
		assert.Equal(t, wdk.ReviewActionResultStatusServiceError, result.NotDelayedResults[0].Status)

		// and db state:
		thenDBState := testabilities.ThenDBState(t, activeStorage)
		thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusSending)
	}

	// when:
	given.Provider().ARC().WhenQueryingTx(txID).WillReturnTransactionWithoutMerklePath()
	result, err := activeStorage.SendWaitingTransactions(t.Context(), -time.Minute)

	// then: the successful re-post is reflected in the returned result.
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.NotDelayedResults, 1)
	assert.Equal(t, txID, string(result.NotDelayedResults[0].TxID))
	assert.Equal(t, wdk.ReviewActionResultStatusSuccess, result.NotDelayedResults[0].Status)

	// and db state:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnmined).
		WithAttempts(tries + 2) // +2: one for the initial sending and one for the final successful send
	// NOTE: attempts == tries+2 == number of ACTUAL post attempts (1 initial send + 3 failed
	// re-sends + 1 successful re-send). This guards that attempts track real posts, not queue events.
}

func TestSendWaitingTransactions_ConcurrentCalls(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and:
	_, signedTx := given.Action(activeStorage).
		WithDelayedBroadcast().
		WillFailOnBroadcast().
		Processed()
	txID := signedTx.TxID().String()

	// and:
	const tries = 100
	var wg sync.WaitGroup

	// and:
	given.Provider().ARC().WhenQueryingTx(txID).WillReturnTransactionWithoutMerklePath()
	given.Provider().ARC().HoldBroadcasting() // simulate long blocking broadcasting

	for range tries {
		wg.Add(1)
		go func() {
			defer wg.Done()

			// when:
			_, err := activeStorage.SendWaitingTransactions(t.Context(), -time.Minute)

			// then:
			assert.NoError(t, err)
		}()
	}

	given.Provider().ARC().ReleaseBroadcasting()
	wg.Wait() // wait for all goroutines to finish

	// then db state:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnmined).
		WithAttempts(2) // +1 for the initial sending and +1 for the final successful send

	// NOTE: even though we called SendWaitingTransactions 100 times, the transaction was sent only once
}

// TestSendWaitingTransactions_HardFailureReturnsJoinedError verifies that when a batch hard-fails
// (here: scripts verification errors out before broadcast), SendWaitingTransactions:
//   - returns a non-nil error (previously it swallowed all errors and returned nil, nil), and
//   - keeps processing the remaining batches (continue-on-error), so the joined error references
//     BOTH failing batches rather than bailing out after the first one.
func TestSendWaitingTransactions_HardFailureReturnsJoinedError(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	givenProvider := given.Provider()
	activeStorage := givenProvider.
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: two independent waiting transactions (distinct amounts => distinct txs => distinct batches).
	_, signedTx1 := given.Action(activeStorage).
		WithDelayedBroadcast().
		WillFailOnBroadcast().
		WithSatoshisToInternalize(5000).
		WithSatoshisToSend(1).
		Processed()
	txID1 := signedTx1.TxID().String()

	_, signedTx2 := given.Action(activeStorage).
		WithDelayedBroadcast().
		WillFailOnBroadcast().
		WithSatoshisToInternalize(6000).
		WithSatoshisToSend(1).
		Processed()
	txID2 := signedTx2.TxID().String()

	// and: both are queued as waiting.
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID1).WithStatus(wdk.ProvenTxStatusSending)
	thenDBState.HasKnownTX(txID2).WithStatus(wdk.ProvenTxStatusSending)

	// and: scripts verification hard-fails for every batch.
	givenProvider.ScriptsVerifier().WillReturnError(fmt.Errorf("mock scripts verifier error"))

	// when:
	result, err := activeStorage.SendWaitingTransactions(t.Context(), -time.Minute)

	// then: a hard failure is surfaced as a non-nil error, and the result is still non-nil.
	require.Error(t, err)
	require.NotNil(t, result)

	// and: both batches were attempted (continue-on-error) - the joined error references both txIDs.
	assert.Contains(t, err.Error(), txID1)
	assert.Contains(t, err.Error(), txID2)

	// and: a hard failure before broadcast must NOT bump attempts (nothing was actually posted);
	// each tx still carries only the single attempt from its initial send.
	thenDBState.HasKnownTX(txID1).WithStatus(wdk.ProvenTxStatusSending).WithAttempts(1)
	thenDBState.HasKnownTX(txID2).WithStatus(wdk.ProvenTxStatusSending).WithAttempts(1)
}

// TestSendWaitingTransactions_DelayedBroadcastCountsOnlyActualPost guards attempts honesty on the
// delayed path: a delayed Process queues the tx WITHOUT bumping attempts, and the single actual
// post (performed by the background broadcaster) bumps it exactly once - so attempts == 1, never
// inflated by a queue-time bump.
func TestSendWaitingTransactions_DelayedBroadcastCountsOnlyActualPost(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a delayed-broadcast action.
	createActionResult, signedTx := given.Action(activeStorage).WithDelayedBroadcast().Created()
	txID := signedTx.TxID().String()

	args := wdk.ProcessActionArgs{
		IsNewTx:    true,
		IsSendWith: false,
		IsNoSend:   false,
		IsDelayed:  true,
		Reference:  to.Ptr(createActionResult.Reference),
		TxID:       to.Ptr(primitives.TXIDHexString(txID)),
		RawTx:      signedTx.Bytes(),
		SendWith:   []primitives.TXIDHexString{},
	}

	// when: processed as delayed (queued to the background broadcaster).
	_, err := activeStorage.ProcessAction(t.Context(), testusers.Alice.AuthID(), args)
	require.NoError(t, err)

	// then: after the background broadcaster actually posts it, attempts reflects exactly one post.
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.WaitForTxStatusByReference(testusers.Alice, createActionResult.Reference, wdk.TxStatusUnproven, 5*time.Second)
	// The background broadcaster bumps attempts after it applies the status, so wait for it.
	require.Eventually(t, func() bool {
		found, err := activeStorage.KnownTxEntity().Read().TxID(txID).Find(t.Context())
		return err == nil && len(found) == 1 && found[0].Attempts == 1
	}, 5*time.Second, 50*time.Millisecond)
	thenDBState.HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnmined).
		WithAttempts(1)
}

// TODO: Add test case for batches when noSend..noSend..sendWith scenario is implemented

// TestSendWaitingTransactions_BroadcastsInCreationOrder pins the sweep's ordering contract.
// Arcade forwards to Teranode in the order it receives transactions, so a child spending an
// unconfirmed parent has to be POSTed after it - and creation order is what puts a parent ahead
// of its children. The sweep used to iterate a map, so the order it posted in was whatever Go's
// map randomisation produced on that run.
func TestSendWaitingTransactions_BroadcastsInCreationOrder(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: enough independent waiting transactions that hitting their creation order by
	// chance is not something a passing run can be explained by (10! orderings).
	const waitingTxs = 10
	createdOrder := make([]string, 0, waitingTxs)
	for i := range waitingTxs {
		_, signedTx := given.Action(activeStorage).
			WithDelayedBroadcast().
			WillFailOnBroadcast().
			WithSatoshisToInternalize(uint64(5000 + 100*i)).
			WithSatoshisToSend(1).
			Processed()
		createdOrder = append(createdOrder, signedTx.TxID().String())
	}

	// and: all of them are queued as waiting.
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	for _, txID := range createdOrder {
		thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusSending)
	}

	// and: the re-post will succeed this time.
	for _, txID := range createdOrder {
		given.Provider().ARC().WhenQueryingTx(txID).WillReturnTransactionWithoutMerklePath()
	}

	// and: only what the sweep posts counts - the failed initial sends are already recorded.
	postsBeforeSweep := len(given.Provider().ARC().PostedTxIDs())

	// when:
	_, err := activeStorage.SendWaitingTransactions(t.Context(), -time.Minute)

	// then:
	require.NoError(t, err)

	// and: every waiting transaction reached ARC, oldest first.
	assert.Equal(t, createdOrder, given.Provider().ARC().PostedTxIDs()[postsBeforeSweep:])
}

// A stream event that advances the tx while send_waiting's POST is in flight owns the
// "broadcasted" report; the late POST result is left out of the results the monitor publishes.
func TestSendWaitingTransactions_ResultSkippedAfterStreamAdvancedTx(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	// and: a tx whose first post failed, so it waits for send_waiting.
	_, signedTx := given.Action(activeStorage).
		WithDelayedBroadcast().
		WillFailOnBroadcast().
		Processed()
	txID := signedTx.TxID().String()

	// and: the next POST blocks once it reaches ARC.
	transport := given.Provider().Transport()
	postsBefore := transport.GetTotalCallCount()
	given.Provider().ARC().HoldBroadcasting()

	// when:
	type sendResult struct {
		res *wdk.ProcessActionResult
		err error
	}
	done := make(chan sendResult, 1)
	go func() {
		res, err := activeStorage.SendWaitingTransactions(t.Context(), -time.Minute)
		done <- sendResult{res, err}
	}()

	// and: the stream reports the tx before the POST returns.
	require.Eventually(t, func() bool { return transport.GetTotalCallCount() > postsBefore }, 5*time.Second, time.Millisecond)
	streamResult, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: "SEEN_ON_NETWORK",
	}, true)
	require.NoError(t, err)
	given.Provider().ARC().ReleaseBroadcasting()
	var sent sendResult
	select {
	case sent = <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for SendWaitingTransactions to return")
	}

	// then: the stream reports "broadcasted"...
	require.Len(t, streamResult.Synchronized, 1)
	assert.Equal(t, wdk.TxUpdateStatusBroadcasted, streamResult.Synchronized[0].Status.ToStandardizedStatus())

	// and: send_waiting does not report it again.
	require.NoError(t, sent.err)
	require.NotNil(t, sent.res)
	for _, res := range sent.res.NotDelayedResults {
		assert.NotEqual(t, txID, res.TxID.String(), "the skipped POST result must not be published")
	}

	// and:
	testabilities.ThenDBState(t, activeStorage).HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnmined)
}
