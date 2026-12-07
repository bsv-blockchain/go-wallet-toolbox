package storage_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/fixtures"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/fixtures/testusers"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/randomizer"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/testabilities"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// The change of a tx the network rejected must stay out of non-delayed funding
// until the network is seen to have the tx, not merely until a broadcaster accepts
// it again. In the incident this guards against, the broadcaster accepted every
// rebroadcast and rejected the tx later, so a demotion that a POST acceptance undid
// left the change spendable for most of each retry cycle.

const requeuedChangeTopUp = 100_000

// a small amount the tx's change can cover on its own
const requeuedChangeSpend = 1_000

func TestRequeuedTxChangeStaysSendingAcrossAcceptedRebroadcast(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	_, signedTx := given.Action(activeStorage).
		WithSatoshisToInternalize(requeuedChangeTopUp).
		Processed()
	txID := signedTx.TxID().String()

	// and: its change funds a non-delayed CreateAction:
	testabilities.ThenFunds(t, testusers.Alice, activeStorage).
		ShouldBeAbleToReserveSatoshis(requeuedChangeSpend)

	// and: the network does not know the tx, and the broadcaster rejects it:
	given.Provider().WhatsOnChain().WillRespondOnTxStatusNotFound()
	_, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: rejectedStatus,
	}, true)
	require.NoError(t, err)

	// then: the tx and its change are 'sending':
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnsent).WithRebroadcastAttempts(1)
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusSending)
	thenDBState.ChangeUTXOsOfTx(testusers.Alice, txID).AllWithStatus(wdk.UTXOStatusSending)

	// and: a non-delayed CreateAction cannot fund from it, a delayed one still can:
	thenFunds := testabilities.ThenFunds(t, testusers.Alice, activeStorage)
	thenFunds.ShouldNotBeAbleToReserveSatoshis(requeuedChangeSpend)
	require.True(t, thenFunds.CanReserveSatoshisWithDelayedBroadcast(requeuedChangeSpend),
		"a delayed broadcast may fund from 'sending' change")

	// and: aborting that delayed action restored its input as 'sending', not 'unproven'
	// (abort re-derives the tier from the parent tx's status):
	thenDBState.ChangeUTXOsOfTx(testusers.Alice, txID).AllWithStatus(wdk.UTXOStatusSending)

	// when: the tx is rebroadcast and the broadcaster accepts it again:
	_, err = activeStorage.SendWaitingTransactions(t.Context(), -time.Minute)
	require.NoError(t, err)

	// then: it is back in flight, but acceptance is not evidence - it stays 'sending':
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnmined)
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusSending)
	thenDBState.ChangeUTXOsOfTx(testusers.Alice, txID).AllWithStatus(wdk.UTXOStatusSending)
	thenFunds.ShouldNotBeAbleToReserveSatoshis(requeuedChangeSpend)

	// when: the network is seen to have the tx:
	_, err = activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: "SEEN_ON_NETWORK",
	}, true)
	require.NoError(t, err)

	// then: the tx and its change are 'unproven' again and fund non-delayed creates:
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnmined)
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusUnproven)
	thenDBState.ChangeUTXOsOfTx(testusers.Alice, txID).AllWithStatus(wdk.UTXOStatusUnproven)
	thenFunds.ShouldBeAbleToReserveSatoshis(requeuedChangeSpend)
}

// A late or replayed RECEIVED (or SENT_TO_NETWORK / ACCEPTED_BY_NETWORK) for a
// requeued tx advances it back in flight, but is not evidence the network has it.
func TestRequeuedTxChangeStaysSendingOnLateReceivedEvent(t *testing.T) {
	for _, status := range []string{"RECEIVED", "SENT_TO_NETWORK", "ACCEPTED_BY_NETWORK"} {
		t.Run(status, func(t *testing.T) {
			// given:
			given, cleanup := testabilities.Given(t)
			defer cleanup()
			activeStorage := given.Provider().
				WithRandomizer(randomizer.NewTestRandomizer()).
				GORM()

			_, signedTx := given.Action(activeStorage).
				WithSatoshisToInternalize(requeuedChangeTopUp).
				Processed()
			txID := signedTx.TxID().String()

			// and: a REJECTED event without evidence requeued it:
			given.Provider().WhatsOnChain().WillRespondOnTxStatusNotFound()
			_, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
				TxID:   txID,
				Status: rejectedStatus,
			}, true)
			require.NoError(t, err)

			// when:
			_, err = activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
				TxID:   txID,
				Status: status,
			}, true)

			// then: in flight again, still 'sending':
			require.NoError(t, err)
			thenDBState := testabilities.ThenDBState(t, activeStorage)
			thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnmined)
			thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusSending)
			thenDBState.ChangeUTXOsOfTx(testusers.Alice, txID).AllWithStatus(wdk.UTXOStatusSending)
			testabilities.ThenFunds(t, testusers.Alice, activeStorage).
				ShouldNotBeAbleToReserveSatoshis(requeuedChangeSpend)
		})
	}
}

// A tx that was never requeued is promoted on acceptance exactly as before: the
// evidence rule applies only once the network has lost or rejected a tx.
func TestNeverRequeuedTxIsPromotedOnReceivedEvent(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()

	_, signedTx := given.Action(activeStorage).
		WithSatoshisToInternalize(requeuedChangeTopUp).
		Processed()
	txID := signedTx.TxID().String()

	// then: broadcast and accepted, never requeued: 'unproven', and it funds creates:
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithRebroadcastAttempts(0)
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusUnproven)
	thenDBState.ChangeUTXOsOfTx(testusers.Alice, txID).AllWithStatus(wdk.UTXOStatusUnproven)
	testabilities.ThenFunds(t, testusers.Alice, activeStorage).
		ShouldBeAbleToReserveSatoshis(requeuedChangeSpend)
}

// a payment to Bob that Bob's non-delayed creates can fund from once it is 'unproven'
const requeuedPaymentToBob = 5_000

// givenRequeuedPaymentBackInFlight processes Alice's payment to Bob, has the network
// reject it (requeued), and has a rebroadcast accepted, so its KnownTx is 'unmined'
// while Alice's copy stays 'sending'. It returns the txid and the payment's AtomicBEEF.
func givenRequeuedPaymentBackInFlight(t *testing.T, given testabilities.StorageFixture, activeStorage *storage.Provider) (string, []byte) {
	t.Helper()

	_, signedTx := given.Action(activeStorage).
		WithSatoshisToInternalize(requeuedChangeTopUp).
		WithSatoshisToSend(requeuedPaymentToBob).
		Processed()
	txID := signedTx.TxID().String()
	beef, err := activeStorage.GetBeefForTransaction(t.Context(), txID, wdk.StorageGetBeefOptions{})
	require.NoError(t, err)
	atomicBEEF, err := beef.AtomicBytes(signedTx.TxID())
	require.NoError(t, err)

	given.Provider().WhatsOnChain().WillRespondOnTxStatusNotFound()
	_, err = activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: rejectedStatus,
	}, true)
	require.NoError(t, err)

	_, err = activeStorage.SendWaitingTransactions(t.Context(), -time.Minute)
	require.NoError(t, err)

	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnmined).WithRebroadcastAttempts(1)
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusSending)

	return txID, atomicBEEF
}

func bobInternalizesPayment(t *testing.T, activeStorage *storage.Provider, atomicBEEF []byte) *wdk.InternalizeActionResult {
	t.Helper()

	result, err := activeStorage.InternalizeAction(t.Context(), testusers.Bob.AuthID(), wdk.InternalizeActionArgs{
		Tx: atomicBEEF,
		Outputs: []*wdk.InternalizeOutput{{
			OutputIndex: 0,
			Protocol:    wdk.WalletPaymentProtocol,
			PaymentRemittance: &wdk.WalletPayment{
				DerivationPrefix:  fixtures.DerivationPrefix,
				DerivationSuffix:  fixtures.DerivationSuffix,
				SenderIdentityKey: fixtures.UserIdentityKeyHex,
			},
		}},
		Description: "payment from a requeued tx",
	})
	require.NoError(t, err)
	require.True(t, result.Accepted)
	return result
}

// Another user internalizing a requeued tx while it is back in flight (KnownTx
// 'unmined' after an accepted rebroadcast, no network evidence yet) must not get
// fundable 'unproven' outputs on it: 'unmined' is not network acceptance for a
// requeued tx. Evidence promotes that user's copy along with the sender's.
func TestInternalizeOfRequeuedTxInFlightStaysSendingUntilEvidence(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()
	txID, atomicBEEF := givenRequeuedPaymentBackInFlight(t, given, activeStorage)

	// when: Bob internalizes the payment:
	result := bobInternalizesPayment(t, activeStorage, atomicBEEF)

	// then: it is tracked, not rebroadcast, and Bob's copy is 'sending' and unfundable:
	require.Empty(t, result.SendWithResults)
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnmined).WithRebroadcastAttempts(1)
	thenDBState.HasUserTransactionByTxID(testusers.Bob, txID).WithStatus(wdk.TxStatusSending)
	thenDBState.ChangeUTXOsOfTx(testusers.Bob, txID).AllWithStatus(wdk.UTXOStatusSending)
	bobFunds := testabilities.ThenFunds(t, testusers.Bob, activeStorage)
	bobFunds.ShouldNotBeAbleToReserveSatoshis(requeuedChangeSpend)

	// when: the network is seen to have the tx:
	_, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: "SEEN_ON_NETWORK",
	}, true)
	require.NoError(t, err)

	// then: both users' copies are 'unproven' and Bob can fund from his:
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusUnproven)
	thenDBState.HasUserTransactionByTxID(testusers.Bob, txID).WithStatus(wdk.TxStatusUnproven)
	thenDBState.ChangeUTXOsOfTx(testusers.Bob, txID).AllWithStatus(wdk.UTXOStatusUnproven)
	bobFunds.ShouldBeAbleToReserveSatoshis(requeuedChangeSpend)
}

// rebroadcast_attempts is never reset, so "was requeued" alone does not mean
// "still waiting for evidence". Once evidence has promoted the existing copies, a
// later internalize is 'unproven' like them, as it is for a tx never requeued.
func TestInternalizeOfRequeuedTxAfterNetworkEvidenceIsUnproven(t *testing.T) {
	// given:
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	activeStorage := given.Provider().
		WithRandomizer(randomizer.NewTestRandomizer()).
		GORM()
	txID, atomicBEEF := givenRequeuedPaymentBackInFlight(t, given, activeStorage)

	// and: the network is seen to have the tx, which promotes Alice's copy:
	_, err := activeStorage.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   txID,
		Status: "SEEN_ON_NETWORK",
	}, true)
	require.NoError(t, err)
	thenDBState := testabilities.ThenDBState(t, activeStorage)
	thenDBState.HasUserTransactionByTxID(testusers.Alice, txID).WithStatus(wdk.TxStatusUnproven)

	// when: Bob internalizes the payment afterwards:
	result := bobInternalizesPayment(t, activeStorage, atomicBEEF)

	// then: Bob's copy is 'unproven' and fundable, with no rebroadcast:
	require.Empty(t, result.SendWithResults)
	thenDBState.HasKnownTX(txID).WithStatus(wdk.ProvenTxStatusUnmined).WithRebroadcastAttempts(1)
	thenDBState.HasUserTransactionByTxID(testusers.Bob, txID).WithStatus(wdk.TxStatusUnproven)
	thenDBState.ChangeUTXOsOfTx(testusers.Bob, txID).AllWithStatus(wdk.UTXOStatusUnproven)
	testabilities.ThenFunds(t, testusers.Bob, activeStorage).
		ShouldBeAbleToReserveSatoshis(requeuedChangeSpend)
}
