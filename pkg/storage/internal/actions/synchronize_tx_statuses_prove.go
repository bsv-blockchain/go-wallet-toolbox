package actions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-softwarelab/common/pkg/slices"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/metrics"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/history"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const (
	// syncProofConcurrency bounds the merkle path lookups of one run that are in flight at once.
	// Proving one tx at a time made a run of a few thousand txs take many minutes against a
	// remote service, far past its budget of about one task interval.
	syncProofConcurrency = 16
	// syncRunBudgetShare is the share of a run's time (up to its context deadline) in which it
	// starts merkle path lookups.
	syncRunBudgetShare = 0.8
	// syncLookupDeadlineShare is the share of a run's time by which the lookups it started must
	// be done: one still running then is cut off, so the rest of the run's time is left for
	// counting attempts, the timeouts, the review and storing the pass cursor. A single lookup
	// may take longer than the reserve between the two shares (a provider call can take up to
	// its own 30 s timeout, and there are two of them).
	syncLookupDeadlineShare = 0.9
	// syncTipLagBlocks is how close to the checked height a proof's block may be for a "not on
	// the main chain" answer to be logged at debug: a chain tracker that has not seen the newest
	// block yet answers that too.
	syncTipLagBlocks = 2
)

// proofResult is what proving one candidate gave.
type proofResult int

const (
	// proofMissing: no usable proof yet (not mined, an error, or a proof the chain rejects).
	// The caller counts a failed attempt.
	proofMissing proofResult = iota
	// proofStored: the proof is checked and committed as mined.
	proofStored
	// proofCutOff: the run cut the lookup off at its lookup deadline. Not an attempt: the
	// timeout was the run's, not the network's, and the next run checks the tx again.
	proofCutOff
)

// proofRun holds what all the lookups of one run share.
type proofRun struct {
	// lookupCtx bounds the network calls; the parent ctx stays for storing results.
	lookupCtx      context.Context
	roots          *rootChecks
	heightForCheck uint
	lookups        statusLookups
}

// proofOutcome is what proving one candidate gave; started is false for a candidate the run
// never got to.
type proofOutcome struct {
	status  wdk.TxSynchronizedStatus
	result  proofResult
	err     error
	started bool
}

// stoppedHere reports whether the run left this candidate for the next run.
func (o proofOutcome) stoppedHere() bool {
	return !o.started || o.result == proofCutOff
}

// proveTxs proves the candidates in order with up to proofConcurrency merkle path lookups in
// flight. It returns the proven statuses in candidate order and the txIDs that got no usable
// proof. After the first error, or once ctx is done, no further candidate is started; the
// statuses proven by then are returned with the error, since each one is already committed as
// mined.
//
// Once the run's time budget is spent it stops starting candidates, and a lookup still running
// at the lookup deadline is cut off; the run then finishes normally. firstUnstarted names the
// first candidate it left for the next run (unstarted or cut off). Attempts are counted only for
// the candidates before it, since the next run continues from there and checks the rest again.
// The exception is giveUpOn, a first candidate the runs before kept cutting off (see
// syncMaxStalledRuns): its cut-off lookup counts as a failed attempt, so the pass moves on.
func (s *synchronizeTxStatuses) proveTxs(ctx context.Context, txsToSync []*entity.KnownTxForStatusSync, heightForCheck uint, lookups statusLookups, giveUpOn string) (_ []wdk.TxSynchronizedStatus, failedAttempts []string, firstUnstarted string, _ error) {
	lookupCtx, cancel := s.lookupContext(ctx)
	defer cancel()

	run := &proofRun{lookupCtx: lookupCtx, roots: newRootChecks(s.services), heightForCheck: heightForCheck, lookups: lookups}
	outcomes := s.startProofs(ctx, run, txsToSync)

	var txStatuses []wdk.TxSynchronizedStatus
	var firstErr error
	stopped := false
	for i, outcome := range outcomes {
		if outcome.result == proofCutOff && giveUpOn != "" && txsToSync[i].TxID == giveUpOn {
			s.logger.WarnContext(ctx, "the proof lookup of this tx was cut off in too many runs in a row, counting a failed attempt and moving on",
				slog.String("txID", giveUpOn), slog.Int("runsInARow", syncMaxStalledRuns))
			outcome.result = proofMissing
		}
		if outcome.stoppedHere() && !stopped {
			stopped = true
			firstUnstarted = txsToSync[i].TxID
		}
		switch {
		case !outcome.started, outcome.result == proofCutOff:
		case outcome.err != nil:
			if firstErr == nil {
				firstErr = outcome.err
			}
		case outcome.result == proofStored:
			txStatuses = append(txStatuses, outcome.status)
		case !stopped:
			failedAttempts = append(failedAttempts, txsToSync[i].TxID)
		}
	}

	if firstErr != nil {
		return txStatuses, nil, "", firstErr
	}
	if err := ctx.Err(); err != nil {
		return txStatuses, nil, "", fmt.Errorf("context canceled, aborting synchronizeTxStatuses: %w", err)
	}
	return txStatuses, failedAttempts, firstUnstarted, nil
}

// startProofs starts the candidates in order, while the run's budget lasts, and waits for the
// ones it started.
func (s *synchronizeTxStatuses) startProofs(ctx context.Context, run *proofRun, txsToSync []*entity.KnownTxForStatusSync) []proofOutcome {
	outcomes := make([]proofOutcome, len(txsToSync))
	budgetEnd, hasBudget := s.lookupBudgetEnd(ctx)
	var failed atomic.Bool

	slots := make(chan struct{}, max(s.proofConcurrency, 1))
	var wg sync.WaitGroup
	for i, txToSync := range txsToSync {
		// Take a slot first, so the checks below see the lookups that finished meanwhile.
		slots <- struct{}{}
		if failed.Load() || ctx.Err() != nil {
			<-slots
			break
		}
		if (hasBudget && s.now().After(budgetEnd)) || run.lookupCtx.Err() != nil {
			<-slots
			s.logger.InfoContext(ctx, "run time budget spent, the next run continues the backlog",
				logging.Number("started", i), logging.Number("candidates", len(txsToSync)))
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			status, result, err := s.proveTx(ctx, run, txToSync)
			if err != nil {
				failed.Store(true)
			}
			outcomes[i] = proofOutcome{status: status, result: result, err: err, started: true}
		})
	}
	wg.Wait()
	return outcomes
}

// lookupBudgetEnd returns the time after which a run starts no more merkle path lookups:
// syncRunBudgetShare of the time left until the ctx deadline. ok is false without a deadline.
func (s *synchronizeTxStatuses) lookupBudgetEnd(ctx context.Context) (end time.Time, ok bool) {
	return s.shareOfTimeLeft(ctx, syncRunBudgetShare)
}

// lookupContext returns the context the run's network calls use: one that ends at
// syncLookupDeadlineShare of the time left until the ctx deadline, or ctx itself without one.
func (s *synchronizeTxStatuses) lookupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := s.shareOfTimeLeft(ctx, syncLookupDeadlineShare)
	if !ok {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, deadline)
}

func (s *synchronizeTxStatuses) shareOfTimeLeft(ctx context.Context, share float64) (time.Time, bool) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return time.Time{}, false
	}
	start := s.now()
	return start.Add(time.Duration(float64(deadline.Sub(start)) * share)), true
}

// proveTx polls the merkle path of one candidate, checks it against the main chain and, when it
// holds, stores the proof. Network calls use run.lookupCtx; storing uses ctx, so a proof found
// just before the lookup deadline is still kept. It reports proofMissing (and no error) when
// there is no usable proof yet, so the caller counts a failed attempt.
func (s *synchronizeTxStatuses) proveTx(ctx context.Context, run *proofRun, txToSync *entity.KnownTxForStatusSync) (wdk.TxSynchronizedStatus, proofResult, error) {
	s.logger.DebugContext(ctx, "synchronizing", slog.String("txID", txToSync.TxID), slog.Uint64("attempts", txToSync.Attempts))

	merkleResult, err := s.services.MerklePath(run.lookupCtx, txToSync.TxID)
	// The services try one provider after another and join their errors: a not-found from one
	// provider says nothing when a later one was cut off, so a cut-off lookup is never "not found".
	if err != nil && (!errors.Is(err, wdk.ErrNotFoundError) || run.lookupCtx.Err() != nil) {
		return s.lookupFailed(ctx, run, txToSync, "failed to get merkle path for transaction", err)
	}

	if err != nil || merkleResult.BlockHeader == nil || merkleResult.MerklePath == nil {
		metrics.RecordManualProofCheck(ctx, metrics.ProofCheckNotFound)
		s.logger.DebugContext(
			ctx,
			"merkle path result is empty, this may be normal if the transaction is not yet mined",
			slog.String("txID", txToSync.TxID),
			slog.String("status", string(txToSync.Status)),
			slog.Any("height", run.heightForCheck),
		)

		return wdk.TxSynchronizedStatus{}, proofMissing, nil
	}

	header, onMainChain, err := mainChainHeader(run.lookupCtx, run.roots, txToSync.TxID, merkleResult)
	if err != nil {
		return s.lookupFailed(ctx, run, txToSync, "failed to check the proof against the main chain", err)
	}
	if !onMainChain {
		s.logProofOffMainChain(ctx, run, txToSync.TxID, header)
		return wdk.TxSynchronizedStatus{}, proofMissing, nil
	}

	metrics.RecordManualProofCheck(ctx, metrics.ProofCheckFound)
	return s.storeProof(ctx, run, txToSync.TxID, merkleResult, header)
}

// lookupFailed handles a failed network call of one candidate: cut off by the run's lookup
// deadline, or a provider error that counts as a failed attempt.
func (s *synchronizeTxStatuses) lookupFailed(ctx context.Context, run *proofRun, txToSync *entity.KnownTxForStatusSync, msg string, err error) (wdk.TxSynchronizedStatus, proofResult, error) {
	if run.lookupCtx.Err() != nil {
		s.logger.DebugContext(ctx, "lookup cut off at the run's lookup deadline, the next run checks the tx again",
			slog.String("txID", txToSync.TxID))
		return wdk.TxSynchronizedStatus{}, proofCutOff, nil
	}

	metrics.RecordManualProofCheck(ctx, metrics.ProofCheckError)
	s.logger.WarnContext(
		ctx,
		msg,
		slog.Any("err", err),
		slog.String("txID", txToSync.TxID),
		slog.Uint64("attempts", txToSync.Attempts),
		slog.String("status", string(txToSync.Status)),
		slog.Any("height", run.heightForCheck),
	)
	return wdk.TxSynchronizedStatus{}, proofMissing, nil
}

// logProofOffMainChain logs a proof the chain does not confirm: at debug when its block is about
// as new as the checked height (the chain tracker may simply not have it yet), else at warn.
func (s *synchronizeTxStatuses) logProofOffMainChain(ctx context.Context, run *proofRun, txID string, header *wdk.MerklePathBlockHeader) {
	metrics.RecordManualProofCheck(ctx, metrics.ProofCheckOffMainChain)

	level := slog.LevelWarn
	if uint(header.Height)+syncTipLagBlocks > run.heightForCheck {
		level = slog.LevelDebug
	}
	s.logger.Log(ctx, level, "ignoring a proof from a block that is not on the main chain",
		slog.String("txID", txID),
		slog.Uint64("blockHeight", uint64(header.Height)),
		slog.String("blockHash", header.Hash),
		slog.String("merkleRoot", header.MerkleRoot),
		slog.Any("height", run.heightForCheck),
	)
}

// storeProof commits a checked proof as mined.
func (s *synchronizeTxStatuses) storeProof(ctx context.Context, run *proofRun, txID string, merkleResult *wdk.MerklePathResult, header *wdk.MerklePathBlockHeader) (wdk.TxSynchronizedStatus, proofResult, error) {
	s.storeLock.Lock()
	defer s.storeLock.Unlock()

	transactionIDs, err := s.transactionRepo.FindTransactionIDsByTxID(ctx, txID)
	if err != nil {
		return wdk.TxSynchronizedStatus{}, proofMissing, fmt.Errorf("failed to find transaction IDs by txID %s: %w", txID, err)
	}

	notes := slices.Map(transactionIDs, func(transactionID uint) history.Builder {
		return history.NewBuilder().NotifyTxOfProof(transactionID)
	})

	err = s.provenTxRepo.UpdateKnownTxAsMined(ctx, &entity.KnownTxAsMined{
		TxID:        txID,
		BlockHeight: header.Height,
		MerklePath:  merkleResult.MerklePath.Bytes(),
		BlockHash:   header.Hash,
		MerkleRoot:  header.MerkleRoot,
		Notes:       notes,
	})
	if err != nil {
		return wdk.TxSynchronizedStatus{}, proofMissing, fmt.Errorf("failed to update proven txs as mined: %w", err)
	}
	metrics.RecordProofApplied(ctx, metrics.ProofSourceManual)

	return wdk.TxSynchronizedStatus{
		TxID:        txID,
		Status:      wdk.ProvenTxStatusCompleted,
		Reference:   run.lookups.references[txID],
		BlockHeight: header.Height,
		BlockHash:   header.Hash,
		MerklePath:  merkleResult.MerklePath,
		MerkleRoot:  header.MerkleRoot,
		Labels:      run.lookups.labels[txID],
	}, proofStored, nil
}
