package actions

import (
	"context"
	"fmt"
	"log/slog"

	pkgentity "github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/satoshi"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

// persistedInternalize is what Internalize needs from the database step once it has committed.
type persistedInternalize struct {
	isMerge         bool
	satoshis        satoshi.Value
	shouldBroadcast bool
}

// persistInternalized stores a verified internalize request in one unit of work: it merges into
// the user's existing record of the tx, or stores the tx as new.
//
// Returns:
//   - whether it merged, the satoshis credited to the user, and whether the tx should be broadcast
//   - the unit of work's error unchanged
func (in *internalize) persistInternalized(ctx context.Context, userID int, args *wdk.InternalizeActionArgs, verified *verifiedInternalizeBeef) (persistedInternalize, error) {
	in.logger.DebugContext(
		ctx, "Checking for existing transaction",
		logging.UserID(userID),
		slog.String("txID", verified.txID),
		slog.String("description", string(args.Description)),
	)

	var persisted persistedInternalize
	err := in.uow.Do(ctx, func(txCtx context.Context, repos Providers) error {
		var uowErr error
		persisted, uowErr = in.persistInUnitOfWork(txCtx, userID, args, verified, repos)
		return uowErr
	})
	if err != nil {
		return persistedInternalize{}, err
	}
	return persisted, nil
}

func (in *internalize) persistInUnitOfWork(ctx context.Context, userID int, args *wdk.InternalizeActionArgs, verified *verifiedInternalizeBeef, repos Providers) (persistedInternalize, error) {
	txID := verified.txID
	storedTx, err := repos.TransactionsRepo().FindTransactionByUserIDAndTxID(ctx, userID, txID)
	if err != nil {
		return persistedInternalize{}, fmt.Errorf("failed to find transaction by userID and txID: %w", err)
	}

	isMerge := storedTx != nil

	if isMerge {
		in.logger.DebugContext(
			ctx, "Transaction already exists - performing merge",
			logging.UserID(userID),
			slog.String("txID", txID),
			slog.String("existingStatus", string(storedTx.Status)),
			slog.String("description", string(args.Description)),
		)
	} else {
		in.logger.DebugContext(
			ctx, "New transaction - creating fresh entry",
			logging.UserID(userID),
			slog.String("txID", txID),
			slog.String("description", string(args.Description)),
		)
	}

	if isMerge && !in.isAllowedMergeStatus(storedTx.Status) {
		return persistedInternalize{}, fmt.Errorf("target transaction of internalizeAction has invalid status: %q", storedTx.Status)
	}

	in.logger.DebugContext(
		ctx, "Processing outputs",
		logging.UserID(userID),
		slog.String("txID", txID),
		slog.Int("outputsToProcess", len(args.Outputs)),
		slog.Bool("isMerge", isMerge),
		slog.String("description", string(args.Description)),
	)

	outputs, satoshis, err := in.makeOutputs(ctx, userID, verified.tx, args.Outputs, isMerge, repos)
	if err != nil {
		return persistedInternalize{}, fmt.Errorf("failed to create new outputs: %w", err)
	}

	in.logger.DebugContext(
		ctx, "Outputs processed successfully",
		logging.UserID(userID),
		slog.String("txID", txID),
		slog.Int("processedOutputsCount", len(outputs)),
		logging.Number("cumulativeSatoshis", satoshis),
		slog.String("description", string(args.Description)),
	)

	if isMerge {
		if err = in.mergeIntoStoredTx(ctx, userID, args, txID, storedTx, outputs, repos); err != nil {
			return persistedInternalize{}, err
		}
		return persistedInternalize{isMerge: true, satoshis: satoshis}, nil
	}

	shouldBroadcast, err := in.storeAsNewTx(ctx, userID, args, verified, satoshis, outputs, repos)
	if err != nil {
		return persistedInternalize{}, err
	}
	return persistedInternalize{satoshis: satoshis, shouldBroadcast: shouldBroadcast}, nil
}

func (in *internalize) mergeIntoStoredTx(
	ctx context.Context,
	userID int,
	args *wdk.InternalizeActionArgs,
	txID string,
	storedTx *pkgentity.Transaction,
	outputs []*OutputToInternalize,
	repos Providers,
) error {
	in.logger.DebugContext(
		ctx, "Upserting existing transaction",
		logging.UserID(userID),
		slog.String("txID", txID),
		slog.Int("labelsCount", len(args.Labels)),
		slog.Int("outputsCount", len(outputs)),
		slog.String("description", string(args.Description)),
	)

	if err := in.upsertExistingTx(ctx, storedTx, outputs, args.Labels, repos); err != nil {
		return fmt.Errorf("failed to upsert outputs (isMerge): %w", err)
	}

	in.logger.DebugContext(
		ctx, "Existing transaction upserted successfully",
		logging.UserID(userID),
		slog.String("txID", txID),
		slog.String("description", string(args.Description)),
	)
	return nil
}

func (in *internalize) storeAsNewTx(
	ctx context.Context,
	userID int,
	args *wdk.InternalizeActionArgs,
	verified *verifiedInternalizeBeef,
	satoshis satoshi.Value,
	outputs []*OutputToInternalize,
	repos Providers,
) (shouldBroadcast bool, err error) {
	in.logger.DebugContext(
		ctx, "Storing new transaction",
		logging.UserID(userID),
		slog.String("txID", verified.txID),
		slog.Int("labelsCount", len(args.Labels)),
		slog.Int("outputsCount", len(outputs)),
		logging.Number("cumulativeSatoshis", satoshis),
		slog.String("description", string(args.Description)),
	)

	shouldBroadcast, err = in.storeNewTx(ctx, userID, args, verified.anchoredBeef, verified.txID, verified.tx, satoshis, outputs, repos)
	if err != nil {
		return false, fmt.Errorf("failed to store new transaction: %w", err)
	}

	in.logger.DebugContext(
		ctx, "New transaction stored successfully",
		logging.UserID(userID),
		slog.String("txID", verified.txID),
		slog.Bool("shouldBroadcast", shouldBroadcast),
		slog.String("description", string(args.Description)),
	)
	return shouldBroadcast, nil
}

// broadcastInternalized posts a newly internalized unproven tx through ProcessAction's
// BackgroundBroadcast path and maps the outcome to the result fields.
//
// A hard broadcast error does not fail the internalize: it is logged, the tx is reported as
// sending, and SendWaitingTransactions retries it later.
func (in *internalize) broadcastInternalized(ctx context.Context, userID int, verified *verifiedInternalizeBeef) ([]wdk.SendWithResult, []wdk.ReviewActionResult) {
	in.logger.DebugContext(
		ctx, "Broadcasting newly internalized unproven transaction",
		logging.UserID(userID),
		slog.String("txID", verified.txID),
	)

	// The internalize caller waits on this broadcast, as in a non-delayed process.
	ctx = wdk.WithBroadcastWaitLimit(ctx, interactiveBroadcastWaitLimit)
	reviewResults, err := in.process.BackgroundBroadcast(ctx, verified.beef, []string{verified.txID})
	if err != nil {
		in.logger.WarnContext(
			ctx, "broadcast after internalize failed; leaving tx for monitor retry",
			logging.UserID(userID),
			slog.String("txID", verified.txID),
			slog.String("error", err.Error()),
		)
		// Surface that a send was attempted so callers can observe in-flight status.
		return []wdk.SendWithResult{{
			TxID:   primitives.TXIDHexString(verified.txID),
			Status: wdk.SendWithResultStatusSending,
		}}, nil
	}
	return sendWithResultsFromReview(reviewResults), reviewResults
}
