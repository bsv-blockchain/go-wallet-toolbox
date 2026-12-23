package actions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/go-softwarelab/common/pkg/must"
	"github.com/go-softwarelab/common/pkg/seq"
	"github.com/go-softwarelab/common/pkg/seq2"
	"github.com/go-softwarelab/common/pkg/to"
	"go.opentelemetry.io/otel/attribute"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	pkgentity "github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	pkgerrors "github.com/bsv-blockchain/go-wallet-toolbox/pkg/errors"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/metrics"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/satoshi"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/history"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/repo"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/service"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/tracing"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

const transactionBatchLength = 16

// interactiveBroadcastWaitLimit bounds how long a broadcast the caller waits on may be
// held while the broadcaster applies backpressure (HTTP 429/503).
const interactiveBroadcastWaitLimit = 3 * time.Second

type process struct {
	postMu                sync.Mutex
	activePosts           map[string]int
	logger                *slog.Logger
	commissionCfg         defs.Commission
	txRepo                TransactionsRepo
	outputRepo            OutputRepo
	knownTxRepo           KnownTxRepo
	commissionRepo        CommissionRepo
	utxoRepo              UTXORepo
	services              wdk.Services
	backgroundBroadcaster *service.BackgroundBroadcaster
	randomizer            wdk.Randomizer
	sendWaitingLock       sync.Mutex
	beefVerifier          wdk.BeefVerifier
	scriptsVerifier       wdk.ScriptsVerifier
	uow                   UnitOfWork
	// maxRebroadcastAttempts bounds how many times an externally rejected (but not
	// double-spend-confirmed) tx is requeued for rebroadcast; 0 means unlimited.
	maxRebroadcastAttempts uint64
	aborter                actionAborter
	// group is the group committer; nil when group commit is off.
	group GroupCommitter

	// overflow* throttle the queue-full warning. A burst rejects hundreds of
	// transactions within a second or two, and one line per rejection would bury
	// the very signal the line exists to carry. Add() sits on the synchronous
	// createAction path, so the throttle must stay lock-free.
	overflowTotal    atomic.Uint64
	overflowSinceLog atomic.Uint64
	overflowLoggedAt atomic.Int64 // unix nanos of the last emitted warning
}

func newProcessAction(
	ctx context.Context,
	logger *slog.Logger,
	txRepo TransactionsRepo,
	commissionCfg defs.Commission,
	outputRepo OutputRepo,
	knownTxRepo KnownTxRepo,
	commissionRepo CommissionRepo,
	utxoRepo UTXORepo,
	uow UnitOfWork,
	services wdk.Services,
	randomizer wdk.Randomizer,
	beefVerifier wdk.BeefVerifier,
	scriptsVerifier wdk.ScriptsVerifier,
	txBroadcastedChannel chan<- wdk.CurrentTxStatus,
	broadcasterSizing service.Sizing,
	maxRebroadcastAttempts uint64,
	aborter actionAborter,
	group GroupCommitter,
) *process {
	logger = logging.Child(logger, "processAction")
	p := &process{
		logger:                 logger,
		commissionCfg:          commissionCfg,
		txRepo:                 txRepo,
		outputRepo:             outputRepo,
		knownTxRepo:            knownTxRepo,
		commissionRepo:         commissionRepo,
		utxoRepo:               utxoRepo,
		uow:                    uow,
		services:               services,
		randomizer:             randomizer,
		beefVerifier:           beefVerifier,
		scriptsVerifier:        scriptsVerifier,
		maxRebroadcastAttempts: maxRebroadcastAttempts,
		aborter:                aborter,
		group:                  group,
	}

	p.backgroundBroadcaster = service.NewBackgroundBroadcaster(ctx, logger, p, txBroadcastedChannel, broadcasterSizing)
	p.backgroundBroadcaster.Start()
	return p
}

func (p *process) Process(ctx context.Context, userID int, args *wdk.ProcessActionArgs) (result *wdk.ProcessActionResult, err error) {
	ctx, span := tracing.StartTracing(ctx, "StorageActions-Process", attribute.Int("userID", userID))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	// Compensation for the action this call is completing: armed for as long as the
	// transaction provably cannot reach the network, so any failure - wherever it happens -
	// gives its reserved inputs back. Only the transaction introduced here is covered; the
	// sendWith companions were parked by their own createAction.
	release := p.newRelease(userID, args)
	defer func() { release.onError(ctx, err) }()

	logger := p.logger.With(logging.UserID(userID))

	logger.InfoContext(
		ctx, "Starting Process Action",
		slog.Bool("isNewTx", args.IsNewTx),
		slog.Bool("isNoSend", args.IsNoSend),
		slog.Bool("isDelayed", args.IsDelayed),
		slog.Int("sendWithCount", len(args.SendWith)),
	)

	if args.IsNewTx {
		logger.DebugContext(
			ctx, "Processing new transaction",
			slog.String("txID", string(to.Value(args.TxID))),
			slog.String("reference", to.Value(args.Reference)),
			slog.Int("rawTxSize", len(args.RawTx)),
		)
		if err = p.processNewTx(ctx, userID, release, args); err != nil {
			return nil, err
		}
	}

	if args.IsNoSend && len(args.SendWith) == 0 {
		logger.DebugContext(
			ctx, "NoSend mode - skipping broadcast",
			slog.String("txID", string(to.Value(args.TxID))),
		)
		// NOTE: SendWith overrides IsNoSend, so if SendWith is NOT empty, we will broadcast txs anyway
		return &wdk.ProcessActionResult{}, nil
	}

	txIDs := p.txIDsToBroadcast(args)

	logger.DebugContext(
		ctx, "Preparing transactions for broadcast",
		slog.Int("txIDsCount", len(txIDs)),
		slog.Bool("isDelayed", args.IsDelayed),
	)

	if len(txIDs) > 1 {
		logger.DebugContext(
			ctx, "Setting batch for multiple transactions",
			slog.Int("batchSize", len(txIDs)),
		)

		if err = p.setBatchForTxs(ctx, txIDs); err != nil {
			return nil, fmt.Errorf("failed to set batch for transactions: %w", err)
		}
	}

	logger.DebugContext(
		ctx, "Broadcasting transactions",
		slog.Int("txIDsCount", len(txIDs)),
		slog.Bool("isDelayed", args.IsDelayed),
	)

	broadcastCtx := ctx
	if !args.IsDelayed {
		// the caller waits on this broadcast: do not hold it through a long broadcaster
		// backpressure pause, leave the tx for a retry instead.
		broadcastCtx = wdk.WithBroadcastWaitLimit(ctx, interactiveBroadcastWaitLimit)
	}
	result, err = p.broadcastTxs(broadcastCtx, txIDs, args.IsDelayed, release, false)
	if err != nil {
		return nil, err
	}

	logger.InfoContext(
		ctx, "Process Action completed",
		slog.Int("sendWithResultsCount", len(result.SendWithResults)),
		slog.Int("notDelayedResultsCount", len(result.NotDelayedResults)),
		slog.Bool("isDelayed", args.IsDelayed),
	)

	return result, nil
}

func (p *process) txIDsToBroadcast(args *wdk.ProcessActionArgs) []string {
	count := len(args.SendWith)
	if args.TxID != nil {
		count++
	}

	result := make([]string, 0, count)
	for _, txID := range args.SendWith {
		result = append(result, string(txID))
	}
	if args.TxID != nil {
		result = append(result, string(*args.TxID))
	}

	return result
}

func (p *process) processNewTx(ctx context.Context, userID int, release *release, args *wdk.ProcessActionArgs) error {
	txlogger := p.logger.With(
		logging.UserID(userID),
		slog.String("reference", to.Value(args.Reference)),
	)

	txlogger.DebugContext(
		ctx, "Building transaction from raw bytes",
		slog.Int("rawTxSize", len(args.RawTx)),
	)

	tx, err := transaction.NewTransactionFromBytes(args.RawTx)
	if err != nil {
		return fmt.Errorf("failed to build transaction object from raw tx bytes: %w", err)
	}

	txID := tx.TxID().String()
	if txID != string(*args.TxID) {
		return fmt.Errorf("txID mismatch: provided %s, calculated from raw tx: %s", *args.TxID, txID)
	}

	txlogger.DebugContext(
		ctx, "Checking nLockTime finality",
		slog.String("txID", txID),
	)

	isFinal, err := p.services.NLockTimeIsFinal(ctx, tx)
	if err != nil {
		return fmt.Errorf("failed to check nLockTime finality: %w", err)
	}
	if !isFinal {
		return fmt.Errorf("transaction nLockTime is not final")
	}

	txlogger.DebugContext(ctx, "Finding transaction by reference")

	txEntity, err := p.txRepo.FindTransactionByReference(ctx, userID, *args.Reference)
	if err != nil {
		return fmt.Errorf("failed to find transaction by reference: %w", err)
	}

	if err = p.validateStateOfTableTx(*args.Reference, txEntity); err != nil {
		// A transaction that is missing, not outgoing, or no longer in a processable status
		// is not an action this call may release - it either belongs to another flow or was
		// already processed, and releasing it would discard state this call never created.
		release.disarm()
		return err
	}

	txlogger.DebugContext(
		ctx, "Finding outputs for transaction validation",
		slog.String("txID", txID),
		slog.Uint64("transactionID", uint64(txEntity.ID)),
	)

	outputs, err := p.outputRepo.FindOutputsByTransactionID(ctx, txEntity.ID)
	if err != nil {
		return fmt.Errorf("failed to find inputs and outputs of transaction: %w", err)
	}

	txlogger.DebugContext(
		ctx, "Validating transaction outputs",
		slog.String("txID", txID),
		slog.Int("outputsCount", len(outputs)),
	)

	err = p.validateNewTxOutputs(tx, outputs)
	if err != nil {
		return err
	}

	if p.commissionCfg.Satoshis > 0 {
		txlogger.DebugContext(
			ctx, "Validating commission",
			slog.String("txID", txID),
			slog.Uint64("transactionID", uint64(txEntity.ID)),
			slog.Uint64("commissionSatoshis", p.commissionCfg.Satoshis),
		)

		if err = p.validateCommission(ctx, userID, txEntity.ID, outputs); err != nil {
			return fmt.Errorf("commission validation failed: %w", err)
		}
	}

	// TODO: Add db transactionID to KnownTx.Notify

	// TODO: Remove too long locking scripts (len > storage.maxOutputScript)

	newTxStatus, newReqStatus := entity.ProcessActionStatuses(args)

	txlogger.DebugContext(
		ctx, "Updating transaction status and raw data",
		slog.String("txID", txID),
		slog.String("newTxStatus", string(newTxStatus)),
		slog.String("newReqStatus", string(newReqStatus)),
	)

	updatedTx := entity.UpdatedTx{
		UserID:        userID,
		TransactionID: txEntity.ID,
		TxID:          txID,
		TxStatus:      newTxStatus,
		ReqTxStatus:   newReqStatus,
		RawTx:         args.RawTx,
		InputBeef:     txEntity.InputBEEF,
		Tx:            tx,
	}
	txNote := history.NewBuilder().ProcessAction(userID)
	err = grouped(ctx, p.group,
		func(ctx context.Context, repos Providers) error {
			return repos.TransactionsRepo().SpendTransaction(ctx, updatedTx, txNote)
		},
		func(ctx context.Context) error {
			return p.txRepo.SpendTransaction(ctx, updatedTx, txNote)
		},
	)
	if err != nil {
		return fmt.Errorf("failed to update transaction: %w", err)
	}

	return nil
}

// newRelease builds the compensation for a ProcessAction call. It is armed only for calls
// that introduce a transaction of their own: sendWith-only calls re-send transactions parked
// by earlier calls, which must be retried rather than abandoned.
func (p *process) newRelease(userID int, args *wdk.ProcessActionArgs) *release {
	release := newRelease(p.logger, p.aborter, userID)
	if args != nil && args.IsNewTx && args.Reference != nil {
		release.arm(*args.Reference)
	}
	return release
}

// ReleaseUnprocessedAction releases the inputs reserved by the action args refer to. It is
// meant for callers that reject a ProcessAction request before Process runs (argument
// validation), and is a no-op for calls that introduce no transaction of their own.
func (p *process) ReleaseUnprocessedAction(ctx context.Context, userID int, args *wdk.ProcessActionArgs, cause error) {
	p.newRelease(userID, args).onError(ctx, cause)
}

func (p *process) validateStateOfTableTx(reference string, tableTx *pkgentity.Transaction) error {
	if tableTx == nil {
		return fmt.Errorf("transaction with reference (%s) not found in the database", reference)
	}

	if !tableTx.IsOutgoing {
		return fmt.Errorf("transaction with reference (%s) is not outgoing", reference)
	}

	if len(tableTx.InputBEEF) == 0 {
		return fmt.Errorf("transaction with reference (%s) has no inputBEEF. This suggests the transaction may have already been processed. Try with (IsNewTx = false)", reference)
	}

	if tableTx.Status != wdk.TxStatusUnsigned && tableTx.Status != wdk.TxStatusUnprocessed {
		return fmt.Errorf("transaction with reference (%s) is not in a valid status for processing", reference)
	}

	return nil
}

func (p *process) validateNewTxOutputs(tx *transaction.Transaction, outputs []*pkgentity.Output) error {
	for _, output := range outputs {
		if output.Change {
			continue
		}

		if output.LockingScript == nil {
			return fmt.Errorf("locking script is nil for output %d", output.ID)
		}

		voutInt := must.ConvertToIntFromUnsigned(output.Vout)
		if voutInt >= len(tx.Outputs) {
			return fmt.Errorf("output index %d is out of range of provided tx outputs count %d", voutInt, len(tx.Outputs))
		}

		fromDB := output.LockingScript
		providedInArgs := tx.Outputs[voutInt].LockingScript.Bytes()
		if !bytes.Equal(providedInArgs, fromDB) {
			return fmt.Errorf("locking script mismatch at vout: %d, provided %x, calculated from raw tx: %x", voutInt, providedInArgs, fromDB)
		}
	}
	return nil
}

func (p *process) validateCommission(ctx context.Context, userID int, transactionID uint, outputs []*pkgentity.Output) error {
	commissionEntity, err := p.commissionRepo.FindCommission(ctx, userID, transactionID)
	if err != nil {
		return fmt.Errorf("failed to find commission for user %d and transaction %d: %w", userID, transactionID, err)
	}

	if commissionEntity == nil {
		return fmt.Errorf("commission not found for user %d and transaction %d", userID, transactionID)
	}

	if len(commissionEntity.LockingScript) == 0 {
		return fmt.Errorf("commission locking script is empty for user %d and transaction %d", userID, transactionID)
	}

	includesCommissionOutput := seq.Exists(
		seq.FromSlice(outputs),
		func(output *pkgentity.Output) bool {
			return satoshi.MustEqual(output.Satoshis, commissionEntity.Satoshis) &&
				output.LockingScript != nil &&
				bytes.Equal(output.LockingScript, commissionEntity.LockingScript)
		},
	)

	if !includesCommissionOutput {
		return fmt.Errorf("transaction %d did not include an output to cover service fee", transactionID)
	}

	return nil
}

// broadcastTxs posts (or queues) the given transactions. release is the caller's compensation:
// it stays armed until the point of no return, so any failure on the way there gives the
// reserved inputs back. The send_waiting sweep passes a never-armed release, because a
// failed retry of an already queued transaction must be retried again, not abandoned.
// dropSkippedResults is set by callers that publish the results as events (see
// postedBroadcast.dropSkippedResults).
func (p *process) broadcastTxs(ctx context.Context, txIDs []string, isDelayed bool, release *release, dropSkippedResults bool) (*wdk.ProcessActionResult, error) {
	logger := p.logger.With(
		slog.Int("txIDsCount", len(txIDs)),
		slog.Bool("isDelayed", isDelayed),
	)

	lookups, err := p.loadBroadcastLookups(ctx, txIDs)
	if err != nil {
		return nil, err
	}

	logger.DebugContext(ctx, "Categorizing transactions by status")

	sendWithResults := make([]wdk.SendWithResult, 0, len(txIDs))
	readyToSendTxIDs, sendWithResults, err := p.partitionBroadcastTxIDs(ctx, logger, txIDs, lookups.knownTxStatuses, sendWithResults)
	if err != nil {
		return nil, err
	}

	if len(sendWithResults) == len(txIDs) {
		logger.DebugContext(
			ctx, "All transactions already broadcasted - returning early",
			slog.Int("alreadySentCount", len(sendWithResults)),
		)
		// All txs are already broadcasted, so we return the results without sending them again
		return &wdk.ProcessActionResult{
			SendWithResults: sendWithResults,
		}, nil
	}

	if len(readyToSendTxIDs) == 0 {
		// This should never happen, because:
		// 1. When all txs are already broadcasted, we return early.
		// 2. If there are txs with other-then-unproven statuses, they should be in the readyToSendTxIDs.
		// So, if we reach this point, it means that the transactions have unsupported broadcast statuses.
		return nil, fmt.Errorf("unsupported broadcast status for all txs: %v", lookups.knownTxStatuses)
	}

	beef, err := p.buildVerifiedBEEF(ctx, logger, readyToSendTxIDs)
	if err != nil {
		return nil, err
	}

	if isDelayed {
		// Point of no return: queueing hands the transaction to the background broadcaster,
		// which may post it at any moment.
		release.disarm()

		return p.queueDelayed(ctx, logger, readyToSendTxIDs, beef, sendWithResults)
	}

	// Point of no return: claiming flags the KnownTx as broadcast, and the post follows
	// immediately - from here the outcome of the transaction is decided by the network, not
	// by this call.
	release.disarm()

	finish := p.trackPostAttempts(readyToSendTxIDs)
	defer finish()
	claim, err := p.claimForPost(ctx, logger, readyToSendTxIDs, beef)
	if err != nil {
		return nil, err
	}
	toPostTxIDs := claim.toPostTxIDs
	if len(toPostTxIDs) == 0 {
		return &wdk.ProcessActionResult{SendWithResults: sendWithResults}, nil
	}

	aggregated, serviceErrors, err := p.postClaimed(ctx, logger, txIDs, claim, beef)
	if err != nil {
		return nil, err
	}

	return p.collectPostedBroadcastResults(ctx, logger, postedBroadcast{
		readyToSendTxIDs:   toPostTxIDs,
		aggregated:         aggregated,
		serviceErrors:      serviceErrors,
		beef:               beef,
		txReferencesLookup: lookups.txReferences,
		txLabelsLookup:     lookups.txLabels,
		sendWithResults:    sendWithResults,
		notDelayedResults:  make([]wdk.ReviewActionResult, 0, len(toPostTxIDs)),
		dropSkippedResults: dropSkippedResults,
	})
}

type postedBroadcast struct {
	readyToSendTxIDs   []string
	aggregated         map[string]*wdk.AggregatedPostedTxID
	serviceErrors      map[string]error
	beef               *transaction.Beef
	txReferencesLookup map[string]string
	txLabelsLookup     map[string][]string
	sendWithResults    []wdk.SendWithResult
	notDelayedResults  []wdk.ReviewActionResult
	// dropSkippedResults leaves out the results whose status write was skipped because
	// another path already moved the tx past the broadcast stage. Set when the results are
	// published as events (send_waiting); a processAction caller still gets every result.
	dropSkippedResults bool
}

// retainClaimed keeps the txIDs that the claim accepted, in the order they were asked for.
// ClaimKnownTxsForBroadcast matches on `tx_id IN (...)` without an ORDER BY, so its result
// carries the database's ordering - typically by txid hex, which says nothing about the order
// these transactions have to reach the network in.
func retainClaimed(txIDs, claimedTxIDs []string) []string {
	if len(claimedTxIDs) == len(txIDs) {
		return txIDs
	}
	claimed := make(map[string]struct{}, len(claimedTxIDs))
	for _, txID := range claimedTxIDs {
		claimed[txID] = struct{}{}
	}
	retained := make([]string, 0, len(claimedTxIDs))
	for _, txID := range txIDs {
		if _, ok := claimed[txID]; ok {
			retained = append(retained, txID)
		}
	}
	return retained
}

func (p *process) partitionBroadcastTxIDs(
	ctx context.Context,
	logger *slog.Logger,
	txIDs []string,
	knownTxStatusesLookup map[string]wdk.ProvenTxReqStatus,
	sendWithResults []wdk.SendWithResult,
) ([]string, []wdk.SendWithResult, error) {
	readyToSendTxIDs := make([]string, 0, len(txIDs))
	for _, txID := range txIDs {
		currentStatus, ok := knownTxStatusesLookup[txID]
		if !ok {
			return nil, nil, fmt.Errorf("transaction status not found for txID %s", txID)
		}

		if !currentStatus.AlreadySent() {
			logger.DebugContext(
				ctx, "Transaction ready to send",
				slog.String("txID", txID),
				slog.String("status", string(currentStatus)),
			)
			readyToSendTxIDs = append(readyToSendTxIDs, txID)
			continue
		}

		logger.DebugContext(
			ctx, "Transaction already sent - adding to results",
			slog.String("txID", txID),
			slog.String("status", string(currentStatus)),
		)
		sendWithResults = append(sendWithResults, wdk.SendWithResult{
			TxID:   primitives.TXIDHexString(txID),
			Status: currentStatus.SendWithResultStatus(),
		})
		logger.DebugContext(ctx, "Creating spendable UTXOs", slog.String("txID", txID))
		if err := p.utxoRepo.CreateUTXOForSpendableOutputsByTxID(ctx, txID); err != nil {
			return nil, nil, fmt.Errorf("failed to make outputs spendable for txID %s: %w", txID, err)
		}
	}
	return readyToSendTxIDs, sendWithResults, nil
}

func (p *process) verifyScriptsForReadyTxs(ctx context.Context, beef *transaction.Beef, readyToSendTxIDs []string) error {
	// Scripts-only verification (not full BEEF verification) because:
	// 1. We're sending EF format to ARC, not BEEF
	// 2. Merkle path validation can fail during block reorgs
	// 3. Input BEEF was validated when creating action with external inputs or during internalization
	for _, txID := range readyToSendTxIDs {
		tx := beef.FindTransaction(txID)
		if tx == nil {
			return fmt.Errorf("transaction %s not found in beef", txID)
		}
		ok, err := p.scriptsVerifier.VerifyScripts(ctx, tx)
		if err != nil {
			return fmt.Errorf("failed to verify scripts for tx %s: %w", txID, err)
		}
		if !ok {
			return fmt.Errorf("scripts validation failed for tx %s", txID)
		}
	}
	return nil
}

func (p *process) collectPostedBroadcastResults(ctx context.Context, logger *slog.Logger, posted postedBroadcast) (*wdk.ProcessActionResult, error) {
	logger.DebugContext(
		ctx, "Processing individual transaction results",
		slog.Int("aggregatedResultsCount", len(posted.aggregated)),
		slog.Int("readyToSendCount", len(posted.readyToSendTxIDs)),
	)

	for _, broadcastedTxID := range posted.readyToSendTxIDs {
		sendWithResult, reviewActionResult, applied, err := p.resultForPostedTx(ctx, logger, broadcastedTxID, posted)
		if err != nil {
			return nil, err
		}
		logBroadcastResult(ctx, p.logger, broadcastedTxID, reviewActionResult.Status)
		if !applied && posted.dropSkippedResults {
			// Another path already moved the tx past the broadcast stage and reported it.
			continue
		}

		logger.DebugContext(
			ctx, "BroadcastTxs completed successfully",
			slog.Int("totalSendWithResults", len(posted.sendWithResults)+1),
			slog.Int("totalNotDelayedResults", len(posted.notDelayedResults)+1),
		)
		posted.sendWithResults = append(posted.sendWithResults, sendWithResult)
		posted.notDelayedResults = append(posted.notDelayedResults, reviewActionResult)
	}

	return &wdk.ProcessActionResult{
		SendWithResults:   posted.sendWithResults,
		NotDelayedResults: posted.notDelayedResults,
	}, nil
}

// logBroadcastResult logs the outcome of posting one transaction: info on success, warn otherwise.
func logBroadcastResult(ctx context.Context, logger *slog.Logger, txID string, status wdk.ReviewActionResultStatus) {
	if status == wdk.ReviewActionResultStatusSuccess {
		logger.InfoContext(ctx, "Successfully broadcasted transaction", slog.String("txID", txID), slog.String("status", string(status)))
		return
	}
	logger.WarnContext(ctx, "Transaction broadcast failed", slog.String("txID", txID), slog.String("status", string(status)))
}

func (p *process) resultForPostedTx(ctx context.Context, logger *slog.Logger, broadcastedTxID string, posted postedBroadcast) (wdk.SendWithResult, wdk.ReviewActionResult, bool, error) {
	aggBroadcastResult, ok := posted.aggregated[broadcastedTxID]
	if !ok {
		logger.DebugContext(
			ctx, "No broadcast result found for transaction - using failed result",
			slog.String("txID", broadcastedTxID),
		)
		sendWithResult, reviewActionResult := p.failedResultForTxID(broadcastedTxID)
		return sendWithResult, reviewActionResult, true, nil
	}

	logger.DebugContext(
		ctx, "Processing broadcast result for transaction",
		slog.String("txID", broadcastedTxID),
		slog.String("aggregatedStatus", string(aggBroadcastResult.Status)),
	)
	sendWithResult, reviewActionResult, applied, err := p.updateSingleTx(
		ctx,
		broadcastedTxID,
		aggBroadcastResult,
		posted.serviceErrors,
		posted.beef,
		posted.readyToSendTxIDs,
		posted.txReferencesLookup[broadcastedTxID],
		posted.txLabelsLookup[broadcastedTxID],
	)
	if err != nil {
		return sendWithResult, reviewActionResult, false, fmt.Errorf(
			"cannot update single tx after broadcast: %w",
			pkgerrors.NewProcessActionError(posted.sendWithResults, posted.notDelayedResults).
				Wrap(pkgerrors.NewTransactionErrorFromTxIDHex(broadcastedTxID)),
		)
	}
	return sendWithResult, reviewActionResult, applied, nil
}

func (p *process) setBatchForTxs(ctx context.Context, txIDs []string) error {
	batch, err := p.randomizer.Base64(transactionBatchLength)
	if err != nil {
		return fmt.Errorf("failed to generate random batch: %w", err)
	}

	err = p.knownTxRepo.SetBatchForKnownTxs(ctx, txIDs, batch)
	if err != nil {
		return fmt.Errorf("failed to set batch for txIDs: %w", err)
	}

	return nil
}

// Keep the durable sending claim intact. Only a post still running in this
// provider can satisfy an explicit retry without scheduling another worker.
func (p *process) trackPostAttempts(ids []string) func() {
	p.postMu.Lock()
	if p.activePosts == nil {
		p.activePosts = make(map[string]int)
	}
	for _, id := range ids {
		p.activePosts[id]++
	}
	p.postMu.Unlock()
	return func() {
		p.postMu.Lock()
		defer p.postMu.Unlock()
		for _, id := range ids {
			p.activePosts[id]--
			if p.activePosts[id] == 0 {
				delete(p.activePosts, id)
			}
		}
	}
}

func (p *process) postInProgress(id string) bool {
	p.postMu.Lock()
	defer p.postMu.Unlock()
	return p.activePosts[id] > 0
}

// delayedSendWithResultStatus is the sendWith result for a transaction a delayed call queued. A
// reorged transaction is waiting for a new proof and is not dead, so it reports sending.
// Terminal failures (invalidTx, doubleSpend) stay failed.
func delayedSendWithResultStatus(status wdk.ProvenTxReqStatus) wdk.SendWithResultStatus {
	if status == wdk.ProvenTxStatusReorg {
		return wdk.SendWithResultStatusSending
	}
	return status.SendWithResultStatus()
}

func (p *process) processDelayedTransactions(ctx context.Context, txIDs []string, beef *transaction.Beef) ([]wdk.SendWithResult, error) {
	sendWithResults := make([]wdk.SendWithResult, 0, len(txIDs))
	queued := make([]string, 0, len(txIDs))
	for _, txID := range txIDs {
		status, err := p.knownTxRepo.QueueDelayedBroadcast(ctx, txID)
		if err != nil {
			return nil, err
		}

		// A previous post can finish inconclusively and leave the durable claim in sending.
		if status == wdk.ProvenTxStatusUnsent || (status == wdk.ProvenTxStatusSending && !p.postInProgress(txID)) {
			queued = append(queued, txID)
		}
		sendWithResults = append(sendWithResults, wdk.SendWithResult{
			TxID:   primitives.TXIDHexString(txID),
			Status: delayedSendWithResultStatus(status),
		})
	}

	if len(queued) == 0 {
		return sendWithResults, nil
	}

	// Published before Add so "waiting" always precedes the broadcast outcome on the
	// same ordered stream.
	p.publishQueuedForBroadcast(ctx, queued)

	added := p.backgroundBroadcaster.Add(ctx, beef, queued)
	if !added {
		p.recordBroadcasterOverflow(ctx, len(queued))
	}

	return sendWithResults, nil
}

// publishQueuedForBroadcast reports the transactions as waiting for broadcast. They are
// already queued, so a failed lookup only skips the event and never fails the action.
func (p *process) publishQueuedForBroadcast(ctx context.Context, txIDs []string) {
	if !p.backgroundBroadcaster.HasSubscriber() {
		return
	}

	references, err := p.txRepo.FindReferencesByTxIDs(ctx, txIDs)
	if err != nil {
		p.logger.WarnContext(ctx, "Failed to find references for queued txs, skipping waiting events", logging.Error(err))
		return
	}
	labels, err := p.txRepo.GetLabelsForTxIDs(ctx, txIDs)
	if err != nil {
		p.logger.WarnContext(ctx, "Failed to find labels for queued txs, skipping waiting events", logging.Error(err))
		return
	}

	statuses := make([]wdk.CurrentTxStatus, 0, len(txIDs))
	for _, txID := range txIDs {
		statuses = append(statuses, wdk.CurrentTxStatus{
			TxID:      txID,
			Status:    wdk.TxUpdateStatusWaiting,
			Reference: references[txID],
			Labels:    labels[txID],
		})
	}
	p.backgroundBroadcaster.PublishTxStatuses(statuses)
}

// broadcasterOverflowLogInterval bounds how often the queue-full warning is
// emitted. The operator needs to know that it happened and how many
// transactions it affected, not one line per transaction.
const broadcasterOverflowLogInterval = 10 * time.Second

// recordBroadcasterOverflow accounts for transactions the delayed-broadcast
// queue refused. They are not lost - the send_waiting cron picks them up - but
// that path drains far more slowly, so this has to be visible at INFO level
// rather than buried in debug logs where nobody reads it.
//
// The count is exact in the metric immediately; the log line is throttled,
// because a burst rejects hundreds of transactions inside a second or two.
func (p *process) recordBroadcasterOverflow(ctx context.Context, txCount int) {
	if txCount <= 0 {
		return
	}

	metrics.RecordBroadcasterOverflow(ctx, txCount)

	p.overflowTotal.Add(uint64(txCount))
	p.overflowSinceLog.Add(uint64(txCount))

	now := time.Now().UnixNano()
	last := p.overflowLoggedAt.Load()
	if last == 0 {
		// First rejection: arm the window instead of logging. The useful line is the
		// one that says how many transactions a burst displaced, not the one that
		// reports the first of them.
		if p.overflowLoggedAt.CompareAndSwap(0, now) {
			return
		}
		last = p.overflowLoggedAt.Load()
	}

	if now-last < int64(broadcasterOverflowLogInterval) {
		return
	}
	if !p.overflowLoggedAt.CompareAndSwap(last, now) {
		// Another goroutine won this window; its line carries our count too, because
		// the pending counter is only drained by the winner.
		return
	}

	p.logBroadcasterOverflow(ctx)
}

// flushBroadcasterOverflow reports whatever the throttle is still holding back.
//
// The sweep calls it, because the sweep is where the consequence surfaces: a burst
// that never recurs would otherwise leave its tail - everything rejected after the
// last windowed warning - unreported, which is exactly the blind spot this whole
// change exists to close. Reporting it next to the sweep also puts cause and effect
// in the same place in the log.
func (p *process) flushBroadcasterOverflow(ctx context.Context) {
	if p.overflowSinceLog.Load() == 0 {
		return
	}
	p.overflowLoggedAt.Store(time.Now().UnixNano())
	p.logBroadcasterOverflow(ctx)
}

func (p *process) logBroadcasterOverflow(ctx context.Context) {
	deferredSinceLastWarning := p.overflowSinceLog.Swap(0)
	if deferredSinceLastWarning == 0 {
		return
	}

	depth, capacity := p.backgroundBroadcaster.QueueStats()
	p.logger.WarnContext(ctx,
		"delayed broadcast queue is full; transactions deferred to the send_waiting cron",
		slog.Uint64("deferredSinceLastWarning", deferredSinceLastWarning),
		slog.Uint64("deferredTotal", p.overflowTotal.Load()),
		slog.Int("queueDepth", depth),
		slog.Int("queueCapacity", capacity),
	)
}

// broadcastResultSkipStatuses are the KnownTx statuses a broadcast result must not transition:
// everything beyond the broadcast stage, plus the terminal failures that only the unfail flow
// may resurrect. It is wider than wdk.ProvenTxReqBeyondBroadcastStageStatuses because it guards
// the first write of updateSingleTx - the terminal failures used to be covered by the
// Transaction CAS that ran before it.
var broadcastResultSkipStatuses = append(
	slices.Clone(wdk.ProvenTxReqBeyondBroadcastStageStatuses),
	wdk.ProvenTxStatusInvalid,
	wdk.ProvenTxStatusDoubleSpend,
)

// updateSingleTx applies one transaction's broadcast result: KnownTx status and history notes,
// the owners' Transaction rows, and the outputs that follow from them.
//
// The shared KnownTx is written before the per-user Transaction rows, matching every other
// multi-table writer in the storage layer; the reverse order deadlocked against the status-sync
// cron, which picks a transaction up while its POST is still in flight. KnownTx is also the
// storage-wide authority on how far a transaction has got, so it carries the guard that makes a
// late or raced result a no-op.
//
// applied is false when that guard skipped the write: another path (e.g. an Arcade SSE event)
// already moved the transaction past the broadcast stage and reported it, so the caller must
// not publish this result.
func (p *process) updateSingleTx(
	ctx context.Context,
	txID string,
	aggBroadcastResult *wdk.AggregatedPostedTxID,
	serviceErrors map[string]error,
	beef *transaction.Beef,
	txIDs []string,
	reference string,
	labels []string,
) (
	sendWithResult wdk.SendWithResult,
	reviewActionResult wdk.ReviewActionResult,
	applied bool,
	err error,
) {
	var (
		newReqStatus wdk.ProvenTxReqStatus
		newTxStatus  wdk.TxStatus
		spendable    bool
	)

	newReqStatus, newTxStatus, spendable, reviewActionResult, sendWithResult, err = p.singleTxBroadcastResult(aggBroadcastResult, txID, serviceErrors, reference, labels)
	if err != nil {
		return sendWithResult, reviewActionResult, false, err
	}

	notes := p.notesForPostBEEF(newReqStatus, aggBroadcastResult, serviceErrors, beef, txIDs)

	apply := func(txCtx context.Context, repos Providers) error {
		var uowErr error
		applied = false
		uowErr = repos.KnownTxRepo().UpdateKnownTxStatus(txCtx, txID, newReqStatus, broadcastResultSkipStatuses, notes)
		if uowErr != nil {
			if errors.Is(uowErr, repo.ErrStatusUpdateSkipped) {
				p.logger.WarnContext(txCtx, "ignoring late broadcast result for transaction beyond broadcast stage",
					slog.String("txID", txID), slog.String("attemptedStatus", string(newReqStatus)), logging.Error(uowErr))
				return nil
			}
			return fmt.Errorf("failed to update known tx status after broadcast: %w", uowErr)
		}
		applied = true

		// A tx the network lost or rejected once (requeued for rebroadcast) is not
		// promoted to 'unproven' by an accepted (re)broadcast: acceptance is not network
		// evidence, and the same broadcaster accepted it before rejecting it. It and its
		// change stay 'sending' until a SEEN_* event, a WhatsOnChain hit or a proof (see
		// repo.demoteToSending).
		txStatus := newTxStatus
		var requeued bool
		if txStatus == wdk.TxStatusUnproven {
			requeued, uowErr = repos.KnownTxRepo().IsRequeuedForRebroadcast(txCtx, txID)
			if uowErr != nil {
				return fmt.Errorf("failed to check whether tx %s was requeued: %w", txID, uowErr)
			}
			if requeued {
				txStatus = wdk.TxStatusSending
			}
		}

		uowErr = repos.TransactionsRepo().UpdateTransactionStatusByTxID(txCtx, txID, txStatus,
			wdk.TxStatusUnprocessed, wdk.TxStatusSending, wdk.TxStatusNoSend, wdk.TxStatusUnproven)
		if uowErr != nil && requeued && errors.Is(uowErr, repo.ErrStatusUpdateSkipped) {
			// Already 'sending' from the demotion: some databases report no affected row
			// for an unchanged value. Nothing to change; carry on.
			uowErr = nil
		}
		if uowErr != nil {
			if errors.Is(uowErr, repo.ErrStatusUpdateSkipped) {
				p.logger.WarnContext(txCtx, "broadcast result not applied to user transactions (no row in the expected pre-proof state)",
					slog.String("txID", txID), slog.String("attemptedStatus", string(newTxStatus)), logging.Error(uowErr))
				return nil
			}
			return fmt.Errorf("failed to update transaction status after broadcast: %w", uowErr)
		}

		if newTxStatus == wdk.TxStatusFailed {
			var transactionIDs []uint
			transactionIDs, uowErr = repos.TransactionsRepo().FindTransactionIDsByTxID(txCtx, txID)
			if uowErr != nil {
				return fmt.Errorf("failed to find transaction IDs for failed tx %s: %w", txID, uowErr)
			}
			for _, id := range transactionIDs {
				// Spent inputs are intentionally NOT restored to spendable here: a
				// missing-inputs/double-spend verdict can be a false positive, and
				// re-spending an input that's actually still valid risks a real double
				// spend. Losing access to the input is safer than that.
				if uowErr = repos.OutputRepo().MarkCreatedOutputsAsNotSpendable(txCtx, id); uowErr != nil {
					return fmt.Errorf("failed to mark created outputs as not spendable for failed tx %s: %w", txID, uowErr)
				}
			}
		}

		if spendable {
			uowErr = repos.UTXORepo().CreateUTXOForSpendableOutputsByTxID(txCtx, txID)
			if uowErr != nil {
				return fmt.Errorf("failed to make outputs spendable after broadcast: %w", uowErr)
			}
		}

		return nil
	}

	err = grouped(ctx, p.group, apply, func(ctx context.Context) error {
		return p.uow.Do(ctx, apply)
	})

	return sendWithResult, reviewActionResult, applied && err == nil, err
}

func (p *process) failedResultForTxID(txID string) (wdk.SendWithResult, wdk.ReviewActionResult) {
	sendWithResult := wdk.SendWithResult{
		TxID:   primitives.TXIDHexString(txID),
		Status: wdk.SendWithResultStatusFailed,
	}
	reviewActionResult := wdk.ReviewActionResult{
		TxID:   primitives.TXIDHexString(txID),
		Status: wdk.ReviewActionResultStatusServiceError,
	}
	return sendWithResult, reviewActionResult
}

func (p *process) notesForPostBEEF(
	provenTxReqStatus wdk.ProvenTxReqStatus,
	aggBroadcastResult *wdk.AggregatedPostedTxID,
	serviceErrors map[string]error,
	beef *transaction.Beef,
	txIDs []string,
) []history.Builder {
	notesCount := 0
	for _, result := range aggBroadcastResult.TxIDResults {
		notesCount += len(result.Notes)
	}

	records := make([]history.Builder, 0, notesCount+len(serviceErrors)+1)

	if len(serviceErrors) > 0 {
		txData := history.BeefObj(beef)

		sortedErrors := seq2.SortByKeys(seq2.FromMap(serviceErrors))
		errorNotes := seq2.MapTo(sortedErrors, func(serviceName string, err error) history.Builder {
			return history.NewBuilder().PostBeefError(serviceName, txData, txIDs, err.Error())
		})
		_ = slices.AppendSeq(records, errorNotes)
	}

	for _, result := range aggBroadcastResult.TxIDResults {
		for _, note := range result.Notes {
			records = append(records, history.NewBuilderFromNote(note))
		}
	}

	records = append(records, history.NewBuilder().AggregateResults(history.AggregatedBroadcastResult{
		StatusNow:         provenTxReqStatus,
		AggStatus:         aggBroadcastResult.Status,
		SuccessCount:      aggBroadcastResult.SuccessCount,
		DoubleSpendCount:  aggBroadcastResult.DoubleSpendCount,
		StatusErrorCount:  aggBroadcastResult.StatusErrorCount,
		ServiceErrorCount: aggBroadcastResult.ServiceErrorCount,
	}))

	return records
}

func (p *process) getKnownTxStatuses(ctx context.Context, txIDs ...string) (map[string]wdk.ProvenTxReqStatus, error) {
	statuses, err := p.knownTxRepo.FindKnownTxStatuses(ctx, txIDs...)
	if err != nil {
		return nil, fmt.Errorf("failed to find known tx status: %w", err)
	}

	lookup := make(map[string]wdk.ProvenTxReqStatus, len(txIDs))
	for _, txID := range txIDs {
		knownTxStatus, statusFound := statuses[txID]
		if !statusFound {
			return nil, fmt.Errorf("known tx status for txID %s not found", txID)
		}

		if knownTxStatus == wdk.ProvenTxStatusUnfail {
			return nil, fmt.Errorf("wrong statuses to proceed with broadcast: %s", knownTxStatus)
		}

		lookup[txID] = knownTxStatus
	}

	return lookup, nil
}

func (p *process) singleTxBroadcastResult(aggBroadcastResult *wdk.AggregatedPostedTxID, txID string, serviceErrors map[string]error, reference string, labels []string) (
	reqStatus wdk.ProvenTxReqStatus,
	txStatus wdk.TxStatus,
	spendable bool,
	reviewActionResult wdk.ReviewActionResult,
	sendWithResult wdk.SendWithResult,
	err error,
) {
	reviewActionResult = wdk.ReviewActionResult{
		TxID:      primitives.TXIDHexString(txID),
		Errors:    wdk.ReviewActionErrors(serviceErrors),
		Reference: reference,
		Labels:    labels,
	}

	sendWithResult = wdk.SendWithResult{
		TxID: primitives.TXIDHexString(txID),
	}

	switch aggBroadcastResult.Status {
	case wdk.AggregatedPostedTxIDSuccess:
		reqStatus = wdk.ProvenTxStatusUnmined
		txStatus = wdk.TxStatusUnproven
		spendable = true
		sendWithResult.Status = wdk.SendWithResultStatusUnproven
		reviewActionResult.Status = wdk.ReviewActionResultStatusSuccess
	case wdk.AggregatedPostedTxIDDoubleSpend:
		reqStatus = wdk.ProvenTxStatusDoubleSpend
		txStatus = wdk.TxStatusFailed
		spendable = false
		sendWithResult.Status = wdk.SendWithResultStatusFailed
		reviewActionResult.Status = wdk.ReviewActionResultStatusDoubleSpend
		reviewActionResult.CompetingTxs = seq.Collect(maps.Keys(aggBroadcastResult.CompetingTxs))
		// TODO: Build reviewActionResult.CompetingBeef
	case wdk.AggregatedPostedTxIDInvalidTx:
		reqStatus = wdk.ProvenTxStatusInvalid
		txStatus = wdk.TxStatusFailed
		spendable = false
		sendWithResult.Status = wdk.SendWithResultStatusFailed
		reviewActionResult.Status = wdk.ReviewActionResultStatusInvalidTx
	case wdk.AggregatedPostedTxIDServiceError:
		reqStatus = wdk.ProvenTxStatusSending
		txStatus = wdk.TxStatusSending
		// P5 (Decision Record v1): no network evidence -> change must not become
		// spendable; SendWaiting retries and the success path creates the UTXOs.
		spendable = false
		sendWithResult.Status = wdk.SendWithResultStatusSending
		reviewActionResult.Status = wdk.ReviewActionResultStatusServiceError
	default:
		err = fmt.Errorf("unknown AggregatedPostedTxIDStatus %s", aggBroadcastResult.Status)
	}

	return reqStatus, txStatus, spendable, reviewActionResult, sendWithResult, err
}

func (p *process) StopBackgroundBroadcaster(ctx context.Context) {
	if p.backgroundBroadcaster != nil {
		p.backgroundBroadcaster.Stop(ctx)
	}
}

// KnownTxStatuses lets the background broadcaster tell a parent that already went
// out by another path from one that is still waiting to be sent.
func (p *process) KnownTxStatuses(ctx context.Context, txIDs []string) (map[string]wdk.ProvenTxReqStatus, error) {
	return p.knownTxRepo.FindKnownTxStatuses(ctx, txIDs...)
}

func (p *process) BackgroundBroadcast(ctx context.Context, beef *transaction.Beef, txIDs []string) ([]wdk.ReviewActionResult, error) {
	// The queued BEEF was built earlier, so re-claim right before posting: a transaction that
	// was aborted (and had its inputs released) while sitting in the queue is no longer
	// claimable and must not reach the network.
	finish := p.trackPostAttempts(txIDs)
	defer finish()
	claimedTxIDs, err := p.knownTxRepo.ClaimKnownTxsForBroadcast(ctx, txIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to claim txs for background broadcast: %w", err)
	}
	if len(claimedTxIDs) == 0 {
		p.logger.InfoContext(ctx, "skipping background broadcast: no transaction is claimable anymore")
		return nil, nil
	}
	// Filter rather than replace: Add() already ordered this item parents-first, and the claim
	// query returns whatever order the database happens to use.
	txIDs = retainClaimed(txIDs, claimedTxIDs)

	results, err := p.services.PostFromBEEF(ctx, beef, txIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to post BEEF in background: %w", err)
	}

	txReferencesLookup, err := p.txRepo.FindReferencesByTxIDs(ctx, txIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to find references for txIDs in background broadcast: %w", err)
	}

	txLabelsLookup, err := p.txRepo.GetLabelsForTxIDs(ctx, txIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to find labels for txIDs in background broadcast: %w", err)
	}

	aggregated := results.Aggregated(txIDs)
	p.confirmDoubleSpends(ctx, aggregated)

	bResults := make([]wdk.ReviewActionResult, 0, len(txIDs))
	postedTxIDs := make([]string, 0, len(txIDs))
	for _, broadcastedTxID := range txIDs {
		aggBroadcastResult, ok := aggregated[broadcastedTxID]
		if !ok {
			return nil, fmt.Errorf("no broadcast result found for txID %s", broadcastedTxID)
		}

		if rateLimited, ok := rateLimitedResult(aggBroadcastResult, results.ServiceErrors(), txReferencesLookup[broadcastedTxID], txLabelsLookup[broadcastedTxID]); ok {
			// Not posted, so there is nothing to record: the claim already left it sending. It
			// may come back here many times before the limit lets it through, so it must not
			// collect attempts or history notes meanwhile.
			p.logger.InfoContext(ctx, "broadcaster rate limit reached, transaction still waiting to be sent", slog.String("txID", broadcastedTxID))
			bResults = append(bResults, rateLimited)
			continue
		}
		postedTxIDs = append(postedTxIDs, broadcastedTxID)

		var (
			reviewActionResult wdk.ReviewActionResult
			applied            bool
		)
		_, reviewActionResult, applied, err = p.updateSingleTx(
			ctx,
			broadcastedTxID,
			aggBroadcastResult,
			results.ServiceErrors(),
			beef,
			txIDs,
			txReferencesLookup[broadcastedTxID],
			txLabelsLookup[broadcastedTxID],
		)
		if err != nil {
			return nil, fmt.Errorf("failed to update single tx after background broadcast (txID: %s): %w", broadcastedTxID, err)
		}

		logBroadcastResult(ctx, p.logger, broadcastedTxID, reviewActionResult.Status)
		if !applied {
			// Another path already moved the tx past the broadcast stage and reported it.
			continue
		}
		bResults = append(bResults, reviewActionResult)
	}

	// Count the attempt only AFTER a completed post round (post + per-tx status/UTXO apply), not
	// before the post. attempts therefore counts completed post rounds. Bumping before the async
	// post would touch the shared known_tx row early and race with concurrent internalize/abort
	// UTXO accounting on MVCC engines (a pre-existing hazard, tracked separately for a later wave).
	// Under-counting on a crash mid-post is the conservative direction: ApplyProofTimeouts then
	// fires later, never earlier. (The foreground broadcastTxs path bumps before its PostFromBEEF
	// because it is synchronous in the caller goroutine and so cannot race this way.)
	if len(postedTxIDs) == 0 {
		return bResults, nil
	}
	if err = p.knownTxRepo.IncreaseKnownTxAttemptsForTxIDs(ctx, postedTxIDs); err != nil {
		return nil, fmt.Errorf("failed to increase known tx attempts in background broadcast: %w", err)
	}

	return bResults, nil
}

// rateLimitedResult returns the result of a transaction the broadcaster's rate limit kept from
// being posted, and false for any other outcome.
func rateLimitedResult(aggBroadcastResult *wdk.AggregatedPostedTxID, serviceErrors map[string]error, reference string, labels []string) (wdk.ReviewActionResult, bool) {
	if aggBroadcastResult.Status != wdk.AggregatedPostedTxIDServiceError {
		return wdk.ReviewActionResult{}, false
	}
	result := wdk.ReviewActionResult{
		TxID:      primitives.TXIDHexString(aggBroadcastResult.TxID),
		Status:    wdk.ReviewActionResultStatusServiceError,
		Errors:    wdk.ReviewActionErrors(serviceErrors),
		Reference: reference,
		Labels:    labels,
	}
	return result, result.RateLimited()
}
