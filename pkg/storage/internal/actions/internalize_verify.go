package actions

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/txutils"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// verifiedInternalizeBeef is the payment BEEF once it has been completed and verified.
type verifiedInternalizeBeef struct {
	beef *transaction.Beef
	// anchoredBeef is the complete graph as bytes, the version storeNewTx persists.
	anchoredBeef []byte
	tx           *transaction.Transaction
	txID         string
}

// verifyInternalizeBeef parses the atomic BEEF of an internalize request and checks it before
// anything is stored.
//
// This function performs the following steps:
//   - restores txid-only ancestors from storage (resolveTxidOnlyAncestors)
//   - verifies the BEEF and hydrates its transactions
//   - captures the anchored graph for storage
//   - verifies the scripts of every unmined transaction
//   - finds the atomic subject transaction
//
// Returns:
//   - the verified BEEF with its subject transaction, or an error for the first check that fails
func (in *internalize) verifyInternalizeBeef(ctx context.Context, userID int, args *wdk.InternalizeActionArgs) (*verifiedInternalizeBeef, error) {
	beef, txIDHash, err := transaction.NewBeefFromAtomicBytes(args.Tx)
	if err != nil {
		return nil, fmt.Errorf("failed to create atomic beef from bytes: %w", err)
	}

	in.logger.DebugContext(
		ctx, "Verifying beef transaction",
		logging.UserID(userID),
		slog.String("txID", txIDHash.String()),
		slog.String("description", string(args.Description)),
	)

	// A payer may legally omit an ancestor this storage already holds, sending it as a BRC-96
	// txid-only entry. Restore those from our own records before anything below inspects the
	// BEEF, so verification sees the same complete graph it would have received in full.
	if err = in.resolveTxidOnlyAncestors(ctx, beef); err != nil {
		return nil, fmt.Errorf("failed to resolve txid-only ancestors: %w", err)
	}

	ok, err := in.beefVerifier.VerifyBeef(ctx, beef, false)
	if err != nil {
		return nil, fmt.Errorf("failed to verify beef: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("provided beef is not valid: %s", txutils.DescribeInvalidBEEF(beef))
	}

	// hydrate txs in beef
	if err = txutils.HydrateBEEF(beef); err != nil {
		return nil, fmt.Errorf("failed to hydrate beef for script verification: %w", err)
	}

	// THE ANCHORED GRAPH, CAPTURED FOR STORAGE -- see storeNewTx for why it is not args.Tx.
	// Taken here because this is the point where beef is known complete: the omitted ancestors
	// are back, VerifyBeef has accepted it, and HydrateBEEF has filled it in.
	anchoredBeef, err := beef.Bytes()
	if err != nil {
		return nil, fmt.Errorf("failed to serialize anchored beef: %w", err)
	}

	if err = in.verifyUnminedScripts(ctx, beef); err != nil {
		return nil, err
	}

	tx := beef.FindAtomicTransactionByHash(txIDHash)
	if tx == nil {
		return nil, fmt.Errorf("atomic beef error: transaction with hash %s not found", txIDHash)
	}

	txID := txIDHash.String()

	in.logger.DebugContext(
		ctx, "BEEF verification completed successfully",
		logging.UserID(userID),
		slog.String("txID", txID),
		slog.String("description", string(args.Description)),
	)

	return &verifiedInternalizeBeef{beef: beef, anchoredBeef: anchoredBeef, tx: tx, txID: txID}, nil
}

// verifyUnminedScripts verifies the scripts of every transaction in the BEEF that has no merkle
// path. Mined transactions are skipped: their scripts were already accepted by the network.
func (in *internalize) verifyUnminedScripts(ctx context.Context, beef *transaction.Beef) error {
	for txIDHash, beefTx := range beef.Transactions {
		// there shouldn't happen a situation when transaction will be nil in beef
		if beefTx.Transaction == nil {
			return fmt.Errorf("failed to find raw tx inside beef, txHash: %s", txIDHash.String())
		}
		// skip already mined txs
		if beefTx.Transaction.MerklePath != nil {
			continue
		}

		txScriptsOk, err := in.scriptsVerifier.VerifyScripts(ctx, beefTx.Transaction)
		if err != nil {
			return fmt.Errorf("script verification failed for tx %s : %w", txIDHash, err)
		}
		if !txScriptsOk {
			return fmt.Errorf("scripts are not valid for tx %s", txIDHash)
		}
	}
	return nil
}
