package storage_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/fixtures/testusers"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/testservices"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/randomizer"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/testabilities"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/testabilities/nosendtest"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const wocEndpointRegex = "whatsonchain(.*)headers"

func TestSynchronizeTx(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	givenProvider := given.Provider()
	activeStorage := givenProvider.GORM()

	// and:
	txSpec, _ := given.Faucet(activeStorage, testusers.Alice).TopUp(100_000)

	// and:
	givenProvider.ARC().WhenQueryingTx(txSpec.ID().String()).WillReturnWithMindedTx()
	givenProvider.WhatsOnChain().OnTipBlockHeaderWillRespondWithOneElementList()
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   testservices.TestBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})

	// when:
	_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())

	// then:
	require.NoError(t, err)

	// and:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.
		HasKnownTX(txSpec.ID().String()).
		WithStatus(wdk.ProvenTxStatusCompleted).
		WithAttempts(0).
		IsMined().
		TxNotes(func(then testabilities.TxNotesAssertion) {
			then.
				Count(1).
				Note("notifyTxOfProof", nil, map[string]any{
					"transactionId": uint(1),
				})
		})

	thenDBState.HasUserTransactionByTxID(testusers.Alice, txSpec.ID().String()).
		WithStatus(wdk.TxStatusCompleted)

	// and:
	require.Equal(t, 1, givenProvider.ServicesSniffer().CountCallsByRegex(wocEndpointRegex))
}

// A provider may keep reporting a proof from a block that lost a reorg. The poll checks the
// proof's root against the main chain and counts it as a failed attempt instead of storing it.
func TestSynchronizeTxIgnoresAProofFromABlockOffTheMainChain(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	givenProvider := given.Provider()
	activeStorage := givenProvider.GORM()

	// and:
	txSpec, _ := given.Faucet(activeStorage, testusers.Alice).TopUp(100_000)

	// and: the provider reports the tx mined, but the block is not on the main chain
	givenProvider.ARC().WhenQueryingTx(txSpec.ID().String()).WillReturnWithMindedTx()
	givenProvider.BHS().OnMerkleRootVerifyResponse(testservices.TestBlockHeight, "", "INVALID")
	givenProvider.WhatsOnChain().OnTipBlockHeaderWillRespondWithOneElementList()
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   testservices.TestBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})

	// when:
	statuses, err := activeStorage.SynchronizeTransactionStatuses(t.Context())

	// then:
	require.NoError(t, err)
	assert.Empty(t, statuses)

	// and: no proof is stored and the failed attempt is counted
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.
		HasKnownTX(txSpec.ID().String()).
		WithStatus(wdk.ProvenTxStatusUnmined).
		WithAttempts(1).
		NotMined()
}

func TestSynchronizeManyTxs(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	givenProvider := given.Provider()
	activeStorage := givenProvider.GORM()

	const count = 150

	// and:
	txIDs := make([]string, count)
	for i := range count {
		txSpec, _ := given.Faucet(activeStorage, testusers.Alice).TopUp(100_000)
		givenProvider.ARC().WhenQueryingTx(txSpec.ID().String()).WillReturnWithMindedTx()
		txIDs[i] = txSpec.ID().String()
	}

	// and:
	givenProvider.WhatsOnChain().OnTipBlockHeaderWillRespondWithOneElementList()
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   testservices.TestBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})

	// when:
	_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())

	// then:
	require.NoError(t, err)

	// and:
	thenDBState := testabilities.ThenDBState(t, activeStorage)

	for _, txID := range txIDs {
		thenDBState.
			HasKnownTX(txID).
			WithStatus(wdk.ProvenTxStatusCompleted).
			IsMined()

		thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).
			WithStatus(wdk.TxStatusCompleted)
	}

	// and:
	require.Equal(t, 1, givenProvider.ServicesSniffer().CountCallsByRegex(wocEndpointRegex))
}

func TestSynchronizeTxEvenIfChainTipIsUnreachable(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	givenProvider := given.Provider()
	activeStorage := givenProvider.GORM()

	// and:
	txSpec, _ := given.Faucet(activeStorage, testusers.Alice).TopUp(100_000)

	// and:
	givenProvider.ARC().WhenQueryingTx(txSpec.ID().String()).WillReturnWithMindedTx()

	// NOTE: WhatsOnChain is unreachable, so we simulate that the chain tip is not available
	_ = givenProvider.WhatsOnChain().WillBeUnreachable()

	// when:
	_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())

	// then: synchronization should succeed but no transactions should be processed
	// because we can't get status for txIDs when WhatsOnChain is unreachable
	require.NoError(t, err)

	// and: transaction should remain unmined since we couldn't filter transactions
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.
		HasKnownTX(txSpec.ID().String()).
		WithStatus(wdk.ProvenTxStatusUnmined).
		NotMined()

	thenDBState.HasUserTransactionByTxID(testusers.Alice, txSpec.ID().String()).
		WithStatus(wdk.TxStatusUnproven)
}

func TestSynchronizeTxForTheSameBlockHeightTwice(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	givenProvider := given.Provider()
	activeStorage := givenProvider.GORM()

	// and:
	txSpec, _ := given.Faucet(activeStorage, testusers.Alice).TopUp(100_000)

	// and:
	servicesSniffer := givenProvider.ServicesSniffer()
	givenProvider.WhatsOnChain().OnTipBlockHeaderWillRespondWithOneElementList()
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   testservices.TestBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})

	// when:
	_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())

	// then:
	require.NoError(t, err)

	// and:
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txSpec.ID().String()).
		NotMined()

	// and:
	require.Equal(t, 1, servicesSniffer.CountCallsByRegex(fmt.Sprintf("arc(.*)tx\\/%s", txSpec.ID())))

	// when:
	_, err = activeStorage.SynchronizeTransactionStatuses(t.Context())

	// then:
	require.NoError(t, err)

	// and:
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txSpec.ID().String()).
		NotMined()

	// and:
	require.Equal(t, 2, servicesSniffer.CountCallsByRegex(wocEndpointRegex))
	require.Equal(t, 1, servicesSniffer.CountCallsByRegex(fmt.Sprintf("arc(.*)tx\\/%s", txSpec.ID())))
	// NOTE: The second call should not trigger a request for the transaction, because the block height is the same
}

func TestSynchronizeTxForTwoDifferentBlockHeights(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	givenProvider := given.Provider()
	activeStorage := givenProvider.GORM()

	// and:
	txSpec, _ := given.Faucet(activeStorage, testusers.Alice).TopUp(100_000)

	// and:
	servicesSniffer := givenProvider.ServicesSniffer()
	givenProvider.WhatsOnChain().OnTipBlockHeaderWillRespondWithOneElementList()
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   testservices.TestBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})

	// when:
	_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())

	// then:
	require.NoError(t, err)

	// and:
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txSpec.ID().String()).
		NotMined()

	// and:
	require.Equal(t, 1, servicesSniffer.CountCallsByRegex(wocEndpointRegex))
	require.Equal(t, 1, servicesSniffer.CountCallsByRegex(fmt.Sprintf("arc(.*)tx\\/%s", txSpec.ID())))

	// given:
	givenProvider.ARC().WhenQueryingTx(txSpec.ID().String()).WillReturnWithMindedTx()
	givenProvider.WhatsOnChain().
		OnTipBlockHeaderWillRespondWithOneElementList(
			testservices.WithTipBlockHeaderHeight(testservices.TestBlockHeight + 1),
		)

	// when:
	_, err = activeStorage.SynchronizeTransactionStatuses(t.Context())

	// then:
	require.NoError(t, err)

	// and:
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txSpec.ID().String()).
		IsMined()

	// and:
	require.Equal(t, 2, servicesSniffer.CountCallsByRegex(wocEndpointRegex))
	require.Equal(t, 2, servicesSniffer.CountCallsByRegex(fmt.Sprintf("arc(.*)tx\\/%s", txSpec.ID())))
	// NOTE: The second call should also trigger a request for the transaction, because the block height is different
}

func TestSynchronizeTxRebroadcastsBroadcastTxAfterMaxAttempts(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	givenProvider := given.Provider()
	cfg := defs.DefaultSynchronizeTxStatuses()
	cfg.ProofCheckAfterBlocks = 0 // poll right away; these tests count attempts
	cfg.MaxAttempts = 3
	activeStorage := givenProvider.
		WithSynchronizeTxStatuses(cfg).
		GORM()

	// and:
	const initialTopUp = 100_000
	_, signedTx := given.Action(activeStorage).
		WithSatoshisToInternalize(initialTopUp).
		Processed()
	txID := signedTx.TxID().String()

	// and:
	givenProvider.ARC().WhenQueryingTx(txID).WillReturnTransactionWithoutMerklePath()
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   testservices.TestBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})

	// when:
	for attempt := uint64(0); attempt < cfg.MaxAttempts-2; attempt++ {
		_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())
		require.NoError(t, err)

		// then:
		testabilities.ThenDBState(t, activeStorage).
			HasKnownTX(txID).
			WithStatus(wdk.ProvenTxStatusUnmined).
			WithAttempts(attempt + 2).
			WasBroadcast(true)
	}

	// when:
	_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())

	// and:
	require.NoError(t, err)
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnsent).
		WithAttempts(0).
		WithRebroadcastAttempts(1).
		WasBroadcast(true).
		NotMined()

	testabilities.ThenDBState(t, activeStorage).
		HasUserTransactionByTxID(testusers.Alice, txID).
		WithStatus(wdk.TxStatusSending) // requeued: the network does not have it

	testabilities.ThenFunds(t, testusers.Alice, activeStorage).
		ShouldNotBeAbleToReserveSatoshis(initialTopUp)
}

func TestSynchronizeTxMaxRebroadcastAttemptsCircuitBreaker(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	givenProvider := given.Provider()
	cfg := defs.DefaultSynchronizeTxStatuses()
	cfg.ProofCheckAfterBlocks = 0 // poll right away; these tests count attempts
	cfg.MaxAttempts = 1
	cfg.MaxRebroadcastAttempts = 2
	activeStorage := givenProvider.
		WithSynchronizeTxStatuses(cfg).
		GORM()

	// and:
	const initialTopUp = 100_000
	_, signedTx := given.Action(activeStorage).
		WithSatoshisToInternalize(initialTopUp).
		Processed()
	txID := signedTx.TxID().String()

	// and:
	givenProvider.ARC().WhenQueryingTx(txID).WillReturnTransactionWithoutMerklePath()
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   testservices.TestBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})

	for cycle := uint64(1); cycle <= cfg.MaxRebroadcastAttempts; cycle++ {
		// when:
		_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())
		require.NoError(t, err)

		// then:
		testabilities.ThenDBState(t, activeStorage).
			HasKnownTX(txID).
			WithStatus(wdk.ProvenTxStatusUnsent).
			WithAttempts(0).
			WithRebroadcastAttempts(cycle).
			WasBroadcast(true)

		testabilities.ThenDBState(t, activeStorage).
			HasUserTransactionByTxID(testusers.Alice, txID).
			WithStatus(wdk.TxStatusSending) // requeued: the network does not have it

		// when:
		_, err = activeStorage.SendWaitingTransactions(t.Context(), -time.Minute)
		require.NoError(t, err)

		// then:
		testabilities.ThenDBState(t, activeStorage).
			HasKnownTX(txID).
			WithStatus(wdk.ProvenTxStatusUnmined).
			WasBroadcast(true)
	}

	// when:
	_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())

	// then:
	require.NoError(t, err)
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusInvalid).
		WithRebroadcastAttempts(cfg.MaxRebroadcastAttempts).
		WasBroadcast(true).
		NotMined()

	testabilities.ThenDBState(t, activeStorage).
		HasUserTransactionByTxID(testusers.Alice, txID).
		WithStatus(wdk.TxStatusFailed)

	// and: the change of a tx whose rebroadcast budget ran out funds no non-delayed
	// CreateAction (the exhausting proof timeout demotes it like a requeue does):
	testabilities.ThenFunds(t, testusers.Alice, activeStorage).
		ShouldNotBeAbleToReserveSatoshis(1_000)
}

func TestSynchronizeTxCircuitBreakerForUnsentBroadcastTx(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	givenProvider := given.Provider()
	cfg := defs.DefaultSynchronizeTxStatuses()
	cfg.ProofCheckAfterBlocks = 0 // poll right away; these tests count attempts
	cfg.MaxAttempts = 1
	cfg.MaxRebroadcastAttempts = 2
	activeStorage := givenProvider.
		WithSynchronizeTxStatuses(cfg).
		GORM()

	// and:
	const initialTopUp = 100_000
	_, signedTx := given.Action(activeStorage).
		WithSatoshisToInternalize(initialTopUp).
		Processed()
	txID := signedTx.TxID().String()

	// and:
	givenProvider.ARC().WhenQueryingTx(txID).WillReturnTransactionWithoutMerklePath()
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   testservices.TestBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})

	for cycle := uint64(1); cycle <= cfg.MaxRebroadcastAttempts; cycle++ {
		// when:
		_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())
		require.NoError(t, err)

		// then:
		testabilities.ThenDBState(t, activeStorage).
			HasKnownTX(txID).
			WithStatus(wdk.ProvenTxStatusUnsent).
			WithAttempts(0).
			WithRebroadcastAttempts(cycle).
			WasBroadcast(true)
	}

	// when:
	_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())

	// then:
	require.NoError(t, err)
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusInvalid).
		WithRebroadcastAttempts(cfg.MaxRebroadcastAttempts).
		WasBroadcast(true).
		NotMined()

	testabilities.ThenDBState(t, activeStorage).
		HasUserTransactionByTxID(testusers.Alice, txID).
		WithStatus(wdk.TxStatusFailed)
}

func TestSynchronizeTxEdgeCases(t *testing.T) {
	tests := map[string]struct {
		setupARCMock func(arcQueryFixture testservices.ARCQueryFixture)
	}{
		"ARC returns transaction without MerklePath": {
			setupARCMock: func(arcQueryFixture testservices.ARCQueryFixture) {
				arcQueryFixture.WillReturnTransactionWithoutMerklePath()
			},
		},
		"ARC returns no body": {
			setupARCMock: func(arcQueryFixture testservices.ARCQueryFixture) {
				arcQueryFixture.WillReturnNoBody()
			},
		},
		"ARC is unreachable": {
			setupARCMock: func(arcQueryFixture testservices.ARCQueryFixture) {
				arcQueryFixture.WillBeUnreachable()
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			given, cleanup := testabilities.Given(t)
			defer cleanup()

			// given:
			givenProvider := given.Provider()
			activeStorage := givenProvider.GORM()

			// and:
			txSpec, _ := given.Faucet(activeStorage, testusers.Alice).TopUp(100_000)

			// and:
			arcQueryFixture := givenProvider.ARC().WhenQueryingTx(txSpec.ID().String())
			givenProvider.WhatsOnChain().OnTipBlockHeaderWillRespondWithOneElementList()
			givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
				ExpectBlockHash:   testservices.TestBlockHash,
				ExpectBlockHeight: int64(testservices.TestBlockHeight),
			})
			test.setupARCMock(arcQueryFixture)

			// when:
			_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())

			// then:
			require.NoError(t, err)

			// NOTE: Error is not returned, because this action tries to synchronize all transactions and skips those that are not found or have no Merkle Path.
		})
	}
}

func TestSynchronizeTxForSameHeightDifferentHash(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	givenProvider := given.Provider()
	activeStorage := givenProvider.GORM()
	txSpec, _ := given.Faucet(activeStorage, testusers.Alice).TopUp(100_000)
	txID := txSpec.ID().String()

	// and: setup mocks for first sync
	givenProvider.ARC().WhenQueryingTx(txID).WillReturnWithMindedTx()
	givenProvider.WhatsOnChain().OnTipBlockHeaderWillRespondWithOneElementList()
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   testservices.TestBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})

	// when: first sync - transaction gets mined
	_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())
	require.NoError(t, err)

	// then: transaction is mined
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusCompleted).
		IsMined()

	// when: reorg happens - invalidate proofs for the block
	err = activeStorage.HandleReorg(t.Context(), []string{testservices.TestBlockHash})
	require.NoError(t, err)

	// then: transaction status is now 'reorg' and proof is invalidated
	thenDBState.HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusReorg).
		NotMined()

	// given: new chain tip has SAME height but DIFFERENT hash (competing block won)
	const newBlockHash = "000000000000000001885e0c6c302cbbacf927e1b5cf7884588973e72f8b9999"
	givenProvider.ARC().WhenQueryingTx(txID).WillReturnWithMindedTx()
	givenProvider.WhatsOnChain().
		OnTipBlockHeaderWillRespondWithOneElementList(
			testservices.WithTipBlockHeaderHeight(testservices.TestBlockHeight),
			testservices.WithTipBlockHeaderHash(newBlockHash),
		)
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   newBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})

	// when: second sync - same height but different hash should not skip
	_, err = activeStorage.SynchronizeTransactionStatuses(t.Context())
	require.NoError(t, err)

	// then: transaction is mined again (re-proven in the new winning block)
	thenDBState.HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusCompleted).
		IsMined()
}

func TestSynchronizeTxNoSendBroadcastedExternally(t *testing.T) {
	t.Run("no send tx broadcasted externally is marked as mined", func(t *testing.T) {
		// given:
		const inputSatoshis = 6

		given, when, _, cleanup := nosendtest.New(t, testusers.Alice)
		defer cleanup()

		activeStorage := given.ActiveProvider()

		// and:
		given.UserOwnsGivenUTXOsToSpend(inputSatoshis)

		// when:
		when.WillSendSats(1).CreateAndProcessNoSendAction(nil)

		// and:
		noSendTxID := when.NoSendTxs()[0]
		given.Provider().ARC().WhenQueryingTx(noSendTxID).WillReturnWithMindedTx()
		given.Provider().WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
			ExpectBlockHash:   testservices.TestBlockHash,
			ExpectBlockHeight: int64(testservices.TestBlockHeight),
		})

		_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())

		// then:
		require.NoError(t, err)

		// and:
		testabilities.ThenDBState(t, activeStorage).
			HasKnownTX(noSendTxID).
			IsMined()

		testabilities.ThenFunds(t, testusers.Alice, activeStorage).
			ShouldBeAbleToReserveSatoshis(inputSatoshis - 2) // -1 satoshi sent - 1 satoshi fee
	})

	t.Run("no send tx not found externally is left as unproven", func(t *testing.T) {
		// given:
		const inputSatoshis = 6

		given, when, _, cleanup := nosendtest.New(t, testusers.Alice)
		defer cleanup()

		activeStorage := given.ActiveProvider()

		// and:
		given.UserOwnsGivenUTXOsToSpend(inputSatoshis)

		// and:
		given.Provider().WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
			ExpectBlockHash:   testservices.TestBlockHash,
			ExpectBlockHeight: int64(testservices.TestBlockHeight),
		})

		// when:
		when.WillSendSats(1).CreateAndProcessNoSendAction(nil)
		_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())

		// then:
		require.NoError(t, err)

		// and:
		noSendTxID := when.NoSendTxs()[0]
		testabilities.ThenDBState(t, activeStorage).
			HasKnownTX(noSendTxID).
			NotMined()

		testabilities.ThenFunds(t, testusers.Alice, activeStorage).
			ShouldNotBeAbleToReserveSatoshis(inputSatoshis - 2)
	})
}

func TestSynchronizeTxFailed_CreatedOutputsAreMarkedNotSpendable(t *testing.T) {
	// Regression test: when sync exhausts retries and marks a TX as invalid/failed,
	// the outputs *created* by that TX must be marked spendable=false.
	// Before this fix they remained spendable=true, corrupting wallet state.

	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	givenProvider := given.Provider()
	cfg := defs.DefaultSynchronizeTxStatuses()
	cfg.ProofCheckAfterBlocks = 0 // poll right away; these tests count attempts
	cfg.MaxAttempts = 1
	cfg.MaxRebroadcastAttempts = 2
	activeStorage := givenProvider.
		WithRandomizer(randomizer.NewTestRandomizer()).
		WithSynchronizeTxStatuses(cfg).
		GORM()

	// and: a TX is processed and broadcast successfully, but merkle proof never arrives
	_, signedTx := given.Action(activeStorage).
		WithSatoshisToInternalize(10_000).
		WithSatoshisToSend(1_000).
		Processed()
	txID := signedTx.TxID().String()

	givenProvider.ARC().WhenQueryingTx(txID).WillReturnTransactionWithoutMerklePath()
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   testservices.TestBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})

	// and: exhaust all rebroadcast attempts (mirrors TestSynchronizeTxCircuitBreakerForUnsentBroadcastTx)
	for cycle := uint64(1); cycle <= cfg.MaxRebroadcastAttempts; cycle++ {
		_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())
		require.NoError(t, err)
	}

	// when: final sync exhausts the circuit breaker and marks the TX invalid/failed
	_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())
	require.NoError(t, err)

	// then: user TX is failed
	testabilities.ThenDBState(t, activeStorage).
		HasUserTransactionByTxID(testusers.Alice, txID).
		WithStatus(wdk.TxStatusFailed)

	// and: outputs created by the failed TX are all not spendable
	txRows, err := activeStorage.TransactionEntity().Read().
		TxID().Equals(txID).
		Find(t.Context())
	require.NoError(t, err)
	require.Len(t, txRows, 1)

	outputs, err := activeStorage.OutputsEntity().Read().
		TransactionID().Equals(txRows[0].ID).
		Find(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, outputs)

	for _, output := range outputs {
		assert.False(t, output.Spendable,
			"output vout=%d from a sync-failed TX must not be spendable", output.Vout)
	}
}

// A broadcast tx the network does not know at all (explicit NOT_FOUND - e.g. rejected by
// the broadcaster after acceptance, or evicted from mempools) can never gain
// confirmations, so it must still accumulate proof attempts and be requeued for
// rebroadcast by ApplyProofTimeouts. Before this fix such txs were dropped by the
// confirmation-depth filter BEFORE their attempts counter grew, so no retry or timeout
// path could ever reach them and they stayed wedged in-flight forever.
func TestSynchronizeTxRequeuesNetworkAbsentTxAfterMaxAttempts(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	givenProvider := given.Provider()
	cfg := defs.DefaultSynchronizeTxStatuses()
	cfg.ProofCheckAfterBlocks = 0 // poll right away; these tests count attempts
	cfg.MaxAttempts = 3
	activeStorage := givenProvider.
		WithSynchronizeTxStatuses(cfg).
		GORM()

	// and: a successfully broadcast transaction (status unmined, attempts=1 from the
	// broadcast itself):
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()

	// and: the network does not know the tx at all:
	givenProvider.WhatsOnChain().WillRespondOnTxStatusNotFound()

	// when: the first sync cycle runs:
	_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())
	require.NoError(t, err)

	// then: the absent tx accumulates a failed attempt instead of being skipped:
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnmined).
		WithAttempts(2).
		WasBroadcast(true)

	// and: its change is still spendable by any CreateAction until it is requeued:
	testabilities.ThenDBState(t, activeStorage).
		ChangeUTXOsOfTx(testusers.Alice, txID).
		AllWithStatus(wdk.UTXOStatusUnproven)

	// when: the second sync cycle crosses MaxAttempts:
	_, err = activeStorage.SynchronizeTransactionStatuses(t.Context())
	require.NoError(t, err)

	// then: the tx is requeued for rebroadcast (send_waiting picks up unsent):
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusUnsent).
		WithAttempts(0).
		WithRebroadcastAttempts(1).
		WasBroadcast(true).
		NotMined()

	testabilities.ThenDBState(t, activeStorage).
		HasUserTransactionByTxID(testusers.Alice, txID).
		WithStatus(wdk.TxStatusSending) // requeued: the network does not have it

	// and: its change is demoted to 'sending', so a non-delayed CreateAction no longer
	// builds on a tx the network does not have:
	testabilities.ThenDBState(t, activeStorage).
		ChangeUTXOsOfTx(testusers.Alice, txID).
		AllWithStatus(wdk.UTXOStatusSending)
}

func TestSynchronizeTxReturnsProvenTxsWhenRunIsCanceled(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	givenProvider := given.Provider()
	activeStorage := givenProvider.GORM()

	// and: three mined txs, proven concurrently
	faucet := given.Faucet(activeStorage, testusers.Alice)
	txIDs := make([]string, 3)
	for i := range txIDs {
		txSpec, _ := faucet.TopUp(100_000)
		txIDs[i] = txSpec.ID().String()
		givenProvider.ARC().WhenQueryingTx(txIDs[i]).WillReturnWithMindedTx()
	}

	givenProvider.WhatsOnChain().OnTipBlockHeaderWillRespondWithOneElementList()
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   testservices.TestBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})

	// and: the run's context expires while the second tx's proof is being fetched
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelOnQuery := func(*http.Request) (*http.Response, error) {
		cancel()
		return httpmock.NewStringResponse(http.StatusNotFound, `{"status":404,"title":"Not found"}`), nil
	}
	for _, arcURL := range []string{defs.ArcURL, defs.ArcTestURL} {
		givenProvider.WhatsOnChain().Transport().RegisterResponder(http.MethodGet, arcURL+"/v1/tx/"+txIDs[1], cancelOnQuery)
	}

	// when:
	results, err := activeStorage.SynchronizeTransactionStatuses(ctx)

	// then: the run fails
	require.ErrorIs(t, err, context.Canceled)

	// and: the tx whose lookup canceled the run is not proven
	returned := make(map[string]bool, len(results))
	for _, result := range results {
		assert.Equal(t, wdk.ProvenTxStatusCompleted, result.Status)
		returned[result.TxID] = true
	}
	assert.False(t, returned[txIDs[1]])

	// and: every tx committed as mined is returned, so its event is not lost; the rest stay
	// unmined for the next run
	for _, txID := range txIDs {
		if returned[txID] {
			testabilities.ThenDBState(t, activeStorage).
				HasKnownTX(txID).
				WithStatus(wdk.ProvenTxStatusCompleted).
				IsMined()
			continue
		}
		testabilities.ThenDBState(t, activeStorage).
			HasKnownTX(txID).
			WithStatus(wdk.ProvenTxStatusUnmined)
	}
}

func TestSynchronizeTxPollsProofOnlyAfterConfiguredBlocks(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given: a manual proof check only after two blocks seen since broadcast
	givenProvider := given.Provider()
	cfg := defs.DefaultSynchronizeTxStatuses()
	cfg.ProofCheckAfterBlocks = 2
	activeStorage := givenProvider.WithSynchronizeTxStatuses(cfg).WithSSEProofs().GORM()

	// and: a broadcast transaction that is already mined
	_, signedTx := given.Action(activeStorage).Processed()
	txID := signedTx.TxID().String()
	givenProvider.ARC().WhenQueryingTx(txID).WillReturnWithMindedTx()
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   testservices.TestBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})
	sniffer := givenProvider.ServicesSniffer()
	arcTxRegex := fmt.Sprintf("arc(.*)tx\\/%s", txID)

	// when: chaintracks announces the first block after the broadcast
	callsBefore := sniffer.CountCallsByRegex(".*")
	err := activeStorage.ProcessNewTip(t.Context(), testservices.TestBlockHeight, testservices.TestBlockHash)
	require.NoError(t, err)

	// then: recording a tip makes no service calls
	require.Equal(t, callsBefore, sniffer.CountCallsByRegex(".*"))

	// when: check_for_proofs runs on that same tip
	givenProvider.WhatsOnChain().OnTipBlockHeaderWillRespondWithOneElementList()
	_, err = activeStorage.SynchronizeTransactionStatuses(t.Context())
	require.NoError(t, err)

	// then: one block is not enough, the proof is not polled
	require.Equal(t, 0, sniffer.CountCallsByRegex(arcTxRegex))
	testabilities.ThenDBState(t, activeStorage).HasKnownTX(txID).NotMined()

	// when: a second block appears
	const secondHash = "0000000000000000025855b1f9b4e2b3bcd8a8d5e2b4e43a2c6de8c0d4f6a1b2"
	err = activeStorage.ProcessNewTip(t.Context(), testservices.TestBlockHeight+1, secondHash)
	require.NoError(t, err)
	givenProvider.WhatsOnChain().OnTipBlockHeaderWillRespondWithOneElementList(
		testservices.WithTipBlockHeaderHeight(testservices.TestBlockHeight+1),
		testservices.WithTipBlockHeaderHash(secondHash),
	)
	_, err = activeStorage.SynchronizeTransactionStatuses(t.Context())
	require.NoError(t, err)

	// then: the tx is overdue, its proof is polled and applied
	require.Equal(t, 1, sniffer.CountCallsByRegex(arcTxRegex))
	testabilities.ThenDBState(t, activeStorage).
		HasKnownTX(txID).
		WithStatus(wdk.ProvenTxStatusCompleted).
		IsMined()
}

func TestProcessNewTipKeepsOnlyTheNewestBlocks(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	cfg := defs.DefaultSynchronizeTxStatuses()
	cfg.ProofCheckAfterBlocks = 2
	activeStorage := given.Provider().WithSynchronizeTxStatuses(cfg).WithSSEProofs().GORM()

	type newestBlock struct {
		Height uint      `json:"height"`
		Hash   string    `json:"hash"`
		SeenAt time.Time `json:"seenAt"`
	}
	newestBlocks := func() []newestBlock {
		raw, ok, err := activeStorage.GetKeyValue(t.Context(), "synchronize_tx_statuses_newest_blocks")
		require.NoError(t, err)
		require.True(t, ok)
		var blocks []newestBlock
		require.NoError(t, json.Unmarshal(raw, &blocks))
		return blocks
	}

	// when:
	err := activeStorage.ProcessNewTip(t.Context(), 100, "hash-100")
	require.NoError(t, err)
	first := newestBlocks()

	// and: the same height again, e.g. a reorg replacing that block
	err = activeStorage.ProcessNewTip(t.Context(), 100, "hash-100-reorg")
	require.NoError(t, err)

	// then: it is not counted twice and keeps its first seen time
	require.Equal(t, first, newestBlocks())

	// when: more blocks than the threshold appear
	for _, height := range []uint32{101, 102} {
		err = activeStorage.ProcessNewTip(t.Context(), height, fmt.Sprintf("hash-%d", height))
		require.NoError(t, err)
	}

	// then: only the two newest are kept, newest first
	blocks := newestBlocks()
	require.Len(t, blocks, 2)
	require.Equal(t, uint(102), blocks[0].Height)
	require.Equal(t, uint(101), blocks[1].Height)
}

func TestProcessNewTipIgnoresLowerHeightFromLaggingSource(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given:
	cfg := defs.DefaultSynchronizeTxStatuses()
	cfg.ProofCheckAfterBlocks = 2
	activeStorage := given.Provider().WithSynchronizeTxStatuses(cfg).WithSSEProofs().GORM()

	type newestBlock struct {
		Height uint      `json:"height"`
		SeenAt time.Time `json:"seenAt"`
	}
	newestBlocks := func() []newestBlock {
		raw, ok, err := activeStorage.GetKeyValue(t.Context(), "synchronize_tx_statuses_newest_blocks")
		require.NoError(t, err)
		require.True(t, ok)
		var blocks []newestBlock
		require.NoError(t, json.Unmarshal(raw, &blocks))
		return blocks
	}

	// and: a gap between the two newest blocks (e.g. after a restart)
	require.NoError(t, activeStorage.ProcessNewTip(t.Context(), 100, "hash-100"))
	require.NoError(t, activeStorage.ProcessNewTip(t.Context(), 102, "hash-102"))
	before := newestBlocks()

	// when: a lagging tip source reports the missing lower block later
	require.NoError(t, activeStorage.ProcessNewTip(t.Context(), 101, "hash-101"))

	// then: it is ignored, so the cutoff never moves past the time 102 was first seen
	require.Equal(t, before, newestBlocks())
	require.Equal(t, uint(102), newestBlocks()[0].Height)
	require.Equal(t, uint(100), newestBlocks()[1].Height)
}

func TestSynchronizeTxDoesNotPollTxBroadcastAfterOldestBlockInWindow(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()

	// given: a manual proof check only after two blocks seen since broadcast
	givenProvider := given.Provider()
	cfg := defs.DefaultSynchronizeTxStatuses()
	cfg.ProofCheckAfterBlocks = 2
	activeStorage := givenProvider.WithSynchronizeTxStatuses(cfg).WithSSEProofs().GORM()

	// and: a tx broadcast before both blocks were seen...
	_, overdueTx := given.Action(activeStorage).Processed()
	overdueTxID := overdueTx.TxID().String()

	const secondHash = "0000000000000000025855b1f9b4e2b3bcd8a8d5e2b4e43a2c6de8c0d4f6a1b2"
	require.NoError(t, activeStorage.ProcessNewTip(t.Context(), testservices.TestBlockHeight, testservices.TestBlockHash))
	require.NoError(t, activeStorage.ProcessNewTip(t.Context(), testservices.TestBlockHeight+1, secondHash))

	// and: ...and a tx broadcast after them
	_, recentTx := given.Action(activeStorage).WithSatoshisToInternalize(20_000).Processed()
	recentTxID := recentTx.TxID().String()

	for _, txID := range []string{overdueTxID, recentTxID} {
		givenProvider.ARC().WhenQueryingTx(txID).WillReturnWithMindedTx()
	}
	givenProvider.WhatsOnChain().WillRespondOnTxStatus(200, testservices.TxStatusExpectation{
		ExpectBlockHash:   testservices.TestBlockHash,
		ExpectBlockHeight: int64(testservices.TestBlockHeight),
	})
	givenProvider.WhatsOnChain().OnTipBlockHeaderWillRespondWithOneElementList(
		testservices.WithTipBlockHeaderHeight(testservices.TestBlockHeight+1),
		testservices.WithTipBlockHeaderHash(secondHash),
	)
	sniffer := givenProvider.ServicesSniffer()

	// when:
	_, err := activeStorage.SynchronizeTransactionStatuses(t.Context())
	require.NoError(t, err)

	// then: only the tx broadcast before the oldest block in the window is polled
	require.Equal(t, 1, sniffer.CountCallsByRegex(fmt.Sprintf("arc(.*)tx\\/%s", overdueTxID)))
	require.Equal(t, 0, sniffer.CountCallsByRegex(fmt.Sprintf("arc(.*)tx\\/%s", recentTxID)))

	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(overdueTxID).WithStatus(wdk.ProvenTxStatusCompleted).IsMined()
	thenDBState.HasKnownTX(recentTxID).NotMined()
}
