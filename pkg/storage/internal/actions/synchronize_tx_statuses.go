package actions

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	stdslices "slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-softwarelab/common/pkg/must"
	"github.com/go-softwarelab/common/pkg/slices"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/metrics"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/history"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/tracing"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const (
	syncTxStatusesPerPage = 1000
	// syncProofConcurrency bounds the merkle path lookups of one run that are in flight at once.
	// Proving one tx at a time made a run of a few thousand txs take many minutes against a
	// remote service, far past its budget of about one task interval.
	syncProofConcurrency = 16
	// syncRunBudgetShare is the share of a run's time (up to its context deadline) in which it
	// starts merkle path lookups; the rest is left to finish them and store the results.
	syncRunBudgetShare            = 0.8
	reviewKnownTxStatusesMaxPages = 10
	reviewKnownTxStatusesPerPage  = 1000
	lastBlockKey                  = "synchronize_tx_statuses_last_block"
	noSendLastCheck               = "synchronize_tx_statuses_last_check_no_send"
	newestBlocksKey               = "synchronize_tx_statuses_newest_blocks"
	passCursorKey                 = "synchronize_tx_statuses_pass_cursor"
)

var statusesReadyToSync = []wdk.ProvenTxReqStatus{
	wdk.ProvenTxStatusCallback,
	wdk.ProvenTxStatusUnmined,
	wdk.ProvenTxStatusSending,
	wdk.ProvenTxStatusUnknown,
	wdk.ProvenTxStatusUnconfirmed,
	wdk.ProvenTxStatusReorg,
}

type synchronizeTxStatuses struct {
	lock sync.Mutex
	// newestBlocksLock is in-process only: two wallet instances on one DB can drop an entry;
	// harmless, the block is counted on the next tip.
	newestBlocksLock     sync.Mutex
	logger               *slog.Logger
	provenTxRepo         KnownTxRepo
	keyValueRepo         KeyValueRepo
	services             wdk.Services
	syncTxStatusesConfig defs.SynchronizeTxStatuses
	// proofCheckAfterBlocks is syncTxStatusesConfig.ProofCheckAfterBlocks when Arcade SSE is available, 0 otherwise.
	proofCheckAfterBlocks uint
	transactionRepo       TransactionsRepo
	outputRepo            OutputRepo
	checkNoSendDuration   time.Duration
	// reorgReproveDelay holds back re-proving reorged txs (status reorg) until their proof
	// was cleared at least this long ago. Zero re-proves them on the next run.
	reorgReproveDelay time.Duration
	uow               UnitOfWork
	// proofConcurrency is how many merkle path lookups one run keeps in flight.
	proofConcurrency int
	// storeLock serializes storing proofs: concurrent writers gain nothing on SQLite and can
	// starve other writers waiting on its lock; the network lookups stay concurrent.
	storeLock sync.Mutex
	now       func() time.Time
}

func newSynchronizeTxStatuses(
	logger *slog.Logger,
	syncTxStatusesConfig defs.SynchronizeTxStatuses,
	reorgReproveDelay time.Duration,
	services wdk.Services,
	provenTxRepo KnownTxRepo,
	keyValueRepo KeyValueRepo,
	transactionRepo TransactionsRepo,
	outputRepo OutputRepo,
	uow UnitOfWork,
) *synchronizeTxStatuses {
	logger = logging.Child(logger, "synchronize_tx_statuses")

	if syncTxStatusesConfig.MaxAttempts == 0 {
		logger.WarnContext(context.Background(), "synchronizeTxStatusesConfig.MaxAttempts is 0 which means that transactions will be tried to synchronize indefinitely; this may lead to performance issues")
	}

	sseProofs := sseProofsAvailable(services)
	proofCheckAfterBlocks := syncTxStatusesConfig.EffectiveProofCheckAfterBlocks(sseProofs)
	logger.InfoContext(context.Background(), "proof polling configured",
		slog.Uint64("proofCheckAfterBlocks", uint64(proofCheckAfterBlocks)),
		slog.Bool("sseProofs", sseProofs),
		slog.Uint64("maxTxsPerRun", uint64(syncTxStatusesConfig.EffectiveMaxTxsPerRun())),
	)

	return &synchronizeTxStatuses{
		logger:                logger,
		proofCheckAfterBlocks: proofCheckAfterBlocks,
		provenTxRepo:          provenTxRepo,
		keyValueRepo:          keyValueRepo,
		syncTxStatusesConfig:  syncTxStatusesConfig,
		services:              services,
		transactionRepo:       transactionRepo,
		outputRepo:            outputRepo,
		checkNoSendDuration:   time.Duration(must.ConvertToInt64FromUnsigned(syncTxStatusesConfig.CheckNoSendPeriodHours)) * time.Hour,
		reorgReproveDelay:     reorgReproveDelay,
		uow:                   uow,
		proofConcurrency:      syncProofConcurrency,
		now:                   time.Now,
	}
}

// sseProofsAvailable reports whether the services can push merkle proofs over SSE (Arcade).
func sseProofsAvailable(services wdk.Services) bool {
	sse, ok := services.(interface{ BroadcastStatusEventsAvailable() bool })
	return ok && sse.BroadcastStatusEventsAvailable()
}

func (s *synchronizeTxStatuses) SynchronizeTxStatuses(ctx context.Context) (txStatuses []wdk.TxSynchronizedStatus, resultErr error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageActions-SynchronizeTxStatuses")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	var heightForCheck uint
	var hashForCheck string

	header, err := s.services.FindChainTipHeader(ctx)
	if err != nil {
		// log warning but continue with sync anyway.
		s.logger.WarnContext(ctx, "failed to find chain tip header, continuing without block tracking", slog.Any("err", err))
	} else {
		heightForCheck = header.Height - s.syncTxStatusesConfig.BlocksDelay
		hashForCheck = header.Hash
		if recordErr := s.recordNewestBlock(ctx, header.Height, header.Hash); recordErr != nil {
			s.logger.WarnContext(ctx, "failed to record newest block", slog.Any("err", recordErr))
		}
	}

	return s.synchronizeTxStatusesInternal(ctx, heightForCheck, hashForCheck)
}

// RecordNewTip records a new chain tip without polling any transaction.
func (s *synchronizeTxStatuses) RecordNewTip(ctx context.Context, tipHeight uint32, tipHash string) (err error) {
	ctx, span := tracing.StartTracing(ctx, "StorageActions-RecordNewTip")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	return s.recordNewestBlock(ctx, uint(tipHeight), tipHash)
}

// NewestBlock is one entry of the newest-blocks list kept in the key-value store.
type NewestBlock struct {
	Height uint      `json:"height"`
	Hash   string    `json:"hash"`
	SeenAt time.Time `json:"seenAt"`
}

func (s *synchronizeTxStatuses) getNewestBlocks(ctx context.Context) ([]NewestBlock, error) {
	obj, ok, err := s.keyValueRepo.Get(ctx, newestBlocksKey)
	if err != nil {
		return nil, fmt.Errorf("failed to get newest blocks: %w", err)
	}
	if !ok {
		return nil, nil
	}

	var blocks []NewestBlock
	if err := json.Unmarshal(obj, &blocks); err != nil {
		return nil, fmt.Errorf("failed to unmarshal newest blocks: %w", err)
	}
	return blocks, nil
}

// recordNewestBlock keeps the ProofCheckAfterBlocks newest blocks with their first-seen time.
// A height already in the list is not replaced, so a reorg does not count as an extra block.
// A height below the newest recorded one is ignored: it comes from a lagging tip source
// (it was mined before the newest block), and recording it with SeenAt = now would break
// the rule that SeenAt rises with height, moving the cutoff past the newest block's SeenAt.
func (s *synchronizeTxStatuses) recordNewestBlock(ctx context.Context, height uint, hash string) error {
	keep := int(s.proofCheckAfterBlocks)
	if keep == 0 {
		return nil
	}

	s.newestBlocksLock.Lock()
	defer s.newestBlocksLock.Unlock()

	blocks, err := s.getNewestBlocks(ctx)
	if err != nil {
		return err
	}
	if stdslices.ContainsFunc(blocks, func(b NewestBlock) bool { return b.Height == height }) {
		return nil
	}
	if len(blocks) > 0 && height < blocks[0].Height {
		return nil
	}

	blocks = append(blocks, NewestBlock{Height: height, Hash: hash, SeenAt: time.Now()})
	stdslices.SortFunc(blocks, func(a, b NewestBlock) int { return cmp.Compare(b.Height, a.Height) })
	blocks = blocks[:min(keep, len(blocks))]

	data, err := json.Marshal(blocks)
	if err != nil {
		return fmt.Errorf("failed to marshal newest blocks: %w", err)
	}
	if err := s.keyValueRepo.Set(ctx, newestBlocksKey, data); err != nil {
		return fmt.Errorf("failed to set newest blocks: %w", err)
	}
	return nil
}

// proofCheckCutoff returns the broadcast time before which a transaction is overdue.
// ok is false when fewer than ProofCheckAfterBlocks blocks have been seen yet.
func (s *synchronizeTxStatuses) proofCheckCutoff(ctx context.Context) (cutoff *time.Time, ok bool, err error) {
	need := int(s.proofCheckAfterBlocks)
	if need == 0 {
		return nil, true, nil
	}

	blocks, err := s.getNewestBlocks(ctx)
	if err != nil {
		return nil, false, err
	}
	if len(blocks) < need {
		return nil, false, nil
	}
	return &blocks[need-1].SeenAt, true, nil
}

func (s *synchronizeTxStatuses) getStatusesReadyToSync(ctx context.Context) ([]wdk.ProvenTxReqStatus, error) {
	lastCheckNoSend, ok, err := s.keyValueRepo.Get(ctx, noSendLastCheck)
	if err != nil {
		return nil, fmt.Errorf("failed to get last check no send: %w", err)
	}

	if !ok {
		return s.statusesWithNoSend(ctx)
	}

	tim, err := time.Parse(time.RFC3339, string(lastCheckNoSend))
	if err != nil {
		s.logger.WarnContext(ctx, "failed to parse last check no send, ignoring and proceeding without no send status", logging.Error(err))
		if err := s.setCurrentTimeAsLastCheckNoSend(ctx); err != nil {
			return nil, fmt.Errorf("failed to set current time as last check no send: %w", err)
		}

		return statusesReadyToSync, nil
	}

	if time.Since(tim) > s.checkNoSendDuration {
		return s.statusesWithNoSend(ctx)
	}

	return statusesReadyToSync, nil
}

func (s *synchronizeTxStatuses) statusesWithNoSend(ctx context.Context) ([]wdk.ProvenTxReqStatus, error) {
	if err := s.setCurrentTimeAsLastCheckNoSend(ctx); err != nil {
		return nil, fmt.Errorf("failed to set current time as last check no send: %w", err)
	}

	return append(stdslices.Clone(statusesReadyToSync), wdk.ProvenTxStatusNoSend), nil
}

func (s *synchronizeTxStatuses) setCurrentTimeAsLastCheckNoSend(ctx context.Context) error {
	newTimestamp := time.Now().Format(time.RFC3339)
	if err := s.keyValueRepo.Set(ctx, noSendLastCheck, []byte(newTimestamp)); err != nil {
		return fmt.Errorf("failed to set last check no send: %w", err)
	}

	return nil
}

type LastBlockValue struct {
	BlockHeight uint   `json:"blockHeight"`
	BlockHash   string `json:"blockHash"`
}

func (s *synchronizeTxStatuses) getLastBlock(ctx context.Context) (*LastBlockValue, bool, error) {
	obj, ok, err := s.keyValueRepo.Get(ctx, lastBlockKey)
	if err != nil {
		return nil, false, fmt.Errorf("failed to get last block height: %w", err)
	}

	if !ok {
		// It seems that it is the first time we are checking the block height
		return nil, false, nil
	}

	var lastBlock LastBlockValue
	if err := json.Unmarshal(obj, &lastBlock); err != nil {
		return nil, false, fmt.Errorf("failed to unmarshal last block height: %w", err)
	}

	if lastBlock.BlockHeight == 0 {
		return nil, false, fmt.Errorf("last block height is zero, this should not happen")
	}

	return &lastBlock, true, nil
}

func (s *synchronizeTxStatuses) setLastBlock(ctx context.Context, height uint, hash string) error {
	lastBlock := LastBlockValue{BlockHeight: height, BlockHash: hash}
	data, err := json.Marshal(lastBlock)
	if err != nil {
		return fmt.Errorf("failed to marshal last block: %w", err)
	}

	if err := s.keyValueRepo.Set(ctx, lastBlockKey, data); err != nil {
		return fmt.Errorf("failed to set last block: %w", err)
	}

	return nil
}

// getPassCursor returns where the open pass over the backlog continues, or nil when no pass
// is open.
func (s *synchronizeTxStatuses) getPassCursor(ctx context.Context) (*entity.KnownTxSyncCursor, error) {
	obj, ok, err := s.keyValueRepo.Get(ctx, passCursorKey)
	if err != nil {
		return nil, fmt.Errorf("failed to get pass cursor: %w", err)
	}
	if !ok {
		return nil, nil
	}

	var cursor *entity.KnownTxSyncCursor
	if err := json.Unmarshal(obj, &cursor); err != nil {
		return nil, fmt.Errorf("failed to unmarshal pass cursor: %w", err)
	}
	return cursor, nil
}

// setPassCursor stores where the open pass continues; nil closes the pass.
func (s *synchronizeTxStatuses) setPassCursor(ctx context.Context, cursor *entity.KnownTxSyncCursor) error {
	data, err := json.Marshal(cursor)
	if err != nil {
		return fmt.Errorf("failed to marshal pass cursor: %w", err)
	}
	if err := s.keyValueRepo.Set(ctx, passCursorKey, data); err != nil {
		return fmt.Errorf("failed to set pass cursor: %w", err)
	}
	return nil
}

// filterTxsByConfirmationDepth filters transactions to only those that have at least BlocksDelay confirmations.
// This prevents unnecessary MerklePath calls for transactions that are not yet sufficiently confirmed.
// If the status service is unavailable, it returns empty results to skip synchronization.
//
// The second return value lists candidate txs the network does NOT know at all (explicit
// NOT_FOUND, as opposed to known-but-unconfirmed). Such txs can never gain confirmations -
// e.g. an externally rejected or mempool-evicted tx - so the caller must count them as
// failed proof attempts; otherwise their attempts counter never grows and ApplyProofTimeouts
// can never requeue (or terminally fail) them, leaving them wedged in-flight forever.
func (s *synchronizeTxStatuses) filterTxsByConfirmationDepth(ctx context.Context, txs []*entity.KnownTxForStatusSync) ([]*entity.KnownTxForStatusSync, []string, error) { //nolint:unparam // error return reserved for future validation
	if len(txs) == 0 {
		return txs, nil, nil
	}

	txIDs := slices.Map(txs, func(tx *entity.KnownTxForStatusSync) string {
		return tx.TxID
	})

	statusResult, err := s.services.GetStatusForTxIDs(ctx, txIDs)
	if err != nil {
		s.logger.WarnContext(
			ctx, "failed to get status for txIDs, skipping synchronization",
			slog.Any("err", err),
			slog.Int("count", len(txs)),
		)
		// Return empty results to skip synchronization when we can't get the status
		return nil, nil, nil
	}

	depthByTxID := make(map[string]int, len(statusResult.Results))
	var absentTxIDs []string
	for _, result := range statusResult.Results {
		if result.Status == wdk.ResultStatusForTxIDNotFound.String() {
			absentTxIDs = append(absentTxIDs, result.TxID)
			continue
		}
		if result.Depth == nil {
			continue
		}

		depthByTxID[result.TxID] = *result.Depth
	}

	filtered := slices.Filter(txs, func(tx *entity.KnownTxForStatusSync) bool {
		depth, ok := depthByTxID[tx.TxID]
		if !ok {
			s.logger.DebugContext(
				ctx, "transaction depth not found or nil, skipping",
				slog.String("txID", tx.TxID),
				slog.String("status", string(tx.Status)),
			)
			return false
		}

		if depth < 0 || uint(depth) < s.syncTxStatusesConfig.BlocksDelay {
			s.logger.DebugContext(
				ctx, "transaction does not have enough confirmations yet",
				slog.String("txID", tx.TxID),
				slog.Int("depth", depth),
				slog.Uint64("requiredDepth", uint64(s.syncTxStatusesConfig.BlocksDelay)),
			)
			return false
		}

		return true
	})

	s.logger.DebugContext(
		ctx, "filtered transactions by confirmation depth",
		slog.Int("total", len(txs)),
		slog.Int("filtered", len(filtered)),
		slog.Int("absent", len(absentTxIDs)),
		slog.Uint64("requiredDepth", uint64(s.syncTxStatusesConfig.BlocksDelay)),
	)

	return filtered, absentTxIDs, nil
}

// synchronizeTxStatusesInternal runs one step of a pass over the backlog of overdue txs.
//
// A pass walks the backlog oldest first, at most MaxTxsPerRun txs per run, each run continuing
// from the cursor the previous one stored. While a pass is open, a run happens every task
// interval; once a run reaches the end of the backlog, the pass closes and the block is marked
// as checked, so the next pass waits for a new block. Each tx is thus checked once per pass and
// never more than once per block, however large the backlog: max_attempts keeps counting blocks,
// and the oldest txs cannot hold back the younger ones.
func (s *synchronizeTxStatuses) synchronizeTxStatusesInternal(ctx context.Context, heightForCheck uint, hashForCheck string) ([]wdk.TxSynchronizedStatus, error) {
	lockAcquired := s.lock.TryLock()
	if !lockAcquired {
		s.logger.DebugContext(ctx, "synchronizeTxStatuses is already running, skipping this run")
		return nil, nil
	}
	defer s.lock.Unlock()

	passCursor, err := s.getPassCursor(ctx)
	if err != nil {
		s.logger.WarnContext(ctx, "failed to read the pass cursor, starting a new pass", slog.Any("err", err))
		passCursor = nil
	}

	if passCursor == nil && s.blockAlreadyChecked(ctx, heightForCheck, hashForCheck) {
		return nil, nil
	}

	txStatuses, next, err := s.doSynchronizeTxStatuses(ctx, heightForCheck, passCursor)
	if err != nil {
		// Partial results are committed and must still be published; the pass cursor and the
		// block stay as they were, so the next run retries the rest.
		return txStatuses, err
	}

	if err := s.setPassCursor(ctx, next); err != nil {
		return txStatuses, fmt.Errorf("successfully synchronized tx statuses, but failed to store the pass cursor: %w", err)
	}

	if next != nil {
		s.logger.InfoContext(ctx, "transaction status backlog exceeds one run, continuing on the next run",
			logging.Number("maxTxsPerRun", s.syncTxStatusesConfig.EffectiveMaxTxsPerRun()),
			logging.Number("height", heightForCheck))
		return txStatuses, nil
	}

	// Save block info after successful completion (only if we have valid height and hash)
	if heightForCheck > 0 && hashForCheck != "" {
		if err := s.setLastBlock(ctx, heightForCheck, hashForCheck); err != nil {
			return txStatuses, fmt.Errorf("successfully synchronized tx statuses, but failed to set last block: %w", err)
		}
	}

	return txStatuses, nil
}

// blockAlreadyChecked reports whether a pass already finished on this block.
func (s *synchronizeTxStatuses) blockAlreadyChecked(ctx context.Context, heightForCheck uint, hashForCheck string) bool {
	lastBlock, ok, err := s.getLastBlock(ctx)
	if err != nil {
		// We still want to proceed with the synchronization, so we log the error and continue
		s.logger.WarnContext(ctx, "failed to check if already checked for this block", slog.Any("err", err))
		return false
	}
	if ok && lastBlock.BlockHeight == heightForCheck && lastBlock.BlockHash == hashForCheck {
		s.logger.DebugContext(ctx, "already checked for this block, skipping",
			slog.Uint64("height", uint64(heightForCheck)),
			slog.String("hash", hashForCheck))
		return true
	}
	return false
}

// doSynchronizeTxStatuses runs one proof check over at most MaxTxsPerRun overdue txs past the
// after cursor (nil = from the start of the backlog). It returns where the next run continues,
// or nil when this run reached the end of the backlog.
func (s *synchronizeTxStatuses) doSynchronizeTxStatuses(ctx context.Context, heightForCheck uint, after *entity.KnownTxSyncCursor) (_ []wdk.TxSynchronizedStatus, next *entity.KnownTxSyncCursor, _ error) {
	statuses, err := s.getStatusesReadyToSync(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get statuses ready to sync: %w", err)
	}

	cutoff, ok, err := s.proofCheckCutoff(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get proof check cutoff: %w", err)
	}
	if !ok {
		metrics.RecordOverdueProofTxs(ctx, 0)
		logging.Trace(ctx, s.logger, "not enough blocks seen yet for a manual proof check", slog.Any("height", heightForCheck))
		return nil, nil, s.finishWithoutSync(ctx)
	}

	txsToSync, reachedEnd, err := s.findTxsReadyForSync(ctx, statuses, cutoff, after)
	if err != nil {
		return nil, nil, err
	}

	if len(txsToSync) == 0 {
		logging.Trace(ctx, s.logger, "no transactions need synchronization", slog.Any("height", heightForCheck))
		return nil, nil, s.finishWithoutSync(ctx)
	}

	txStatuses, firstUnstarted, err := s.syncCandidates(ctx, heightForCheck, statuses, txsToSync)
	if err != nil {
		return txStatuses, nil, err
	}

	switch {
	case firstUnstarted != "":
		// The time budget ran out: the next run starts with the first tx this one never looked up.
		next = cursorBefore(txsToSync, firstUnstarted, after)
	case !reachedEnd:
		next = txsToSync[len(txsToSync)-1].CursorOf()
	}
	return txStatuses, next, nil
}

// cursorBefore returns the cursor from which a page starts with the given tx: the position of
// the tx before it, or the cursor the run itself started from when it is the first one.
func cursorBefore(txs []*entity.KnownTxForStatusSync, txID string, runStart *entity.KnownTxSyncCursor) *entity.KnownTxSyncCursor {
	idx := stdslices.IndexFunc(txs, func(tx *entity.KnownTxForStatusSync) bool { return tx.TxID == txID })
	if idx > 0 {
		return txs[idx-1].CursorOf()
	}
	if runStart != nil {
		return runStart
	}
	// The zero cursor lies before every tx, and unlike nil it keeps the pass open.
	return &entity.KnownTxSyncCursor{}
}

// syncCandidates checks the given overdue txs against the network: it proves the mined ones,
// counts a failed attempt for the rest and applies the proof timeouts.
// firstUnstarted names the first tx the run had no time left to look up ("" when it got to
// all of them).
func (s *synchronizeTxStatuses) syncCandidates(ctx context.Context, heightForCheck uint, statuses []wdk.ProvenTxReqStatus, txsToSync []*entity.KnownTxForStatusSync) (_ []wdk.TxSynchronizedStatus, firstUnstarted string, _ error) {
	txsToSync, absentTxIDs, err := s.filterTxsByConfirmationDepth(ctx, txsToSync)
	if err != nil {
		return nil, "", fmt.Errorf("failed to filter txs by confirmation depth: %w", err)
	}

	if len(txsToSync) == 0 && len(absentTxIDs) == 0 {
		logging.Trace(ctx, s.logger, "no transactions with sufficient confirmations to synchronize", slog.Any("height", heightForCheck), slog.Uint64("requiredDepth", uint64(s.syncTxStatusesConfig.BlocksDelay)))
		return nil, "", s.finishWithoutSync(ctx)
	}

	txIDs := slices.Map(txsToSync, func(tx *entity.KnownTxForStatusSync) string {
		return tx.TxID
	})
	// Absent (network-NOT_FOUND) txs are not proof candidates, but their emitted status
	// updates (from ApplyProofTimeouts below) still need references and labels.
	lookupTxIDs := append(stdslices.Clone(txIDs), absentTxIDs...)

	s.logger.InfoContext(ctx, "synchronizing transaction statuses", logging.Number("count", len(txsToSync)), logging.Number("height", heightForCheck))

	lookups, err := s.loadStatusLookups(ctx, lookupTxIDs)
	if err != nil {
		return nil, "", err
	}

	// From here on every return carries txStatuses: each entry is already committed as mined,
	// and a completed tx is never selected again, so dropping it would lose its event for good.
	txStatuses, failedAttempts, firstUnstarted, err := s.proveTxs(ctx, txsToSync, heightForCheck, lookups)
	if err != nil {
		return txStatuses, "", err
	}

	// Count network-NOT_FOUND txs as failed attempts too: they can never be found by the
	// MerklePath poll, and without a growing attempts counter ApplyProofTimeouts would
	// never requeue or terminally fail them (the "rejected but wedged in-flight" bug).
	failedAttempts = append(failedAttempts, absentTxIDs...)

	timeoutStatuses, err := s.applyAttemptsAndTimeouts(ctx, failedAttempts, statuses, lookups)
	if err != nil {
		return txStatuses, "", err
	}
	txStatuses = append(txStatuses, timeoutStatuses...)

	if err := s.reviewKnownTxStatuses(ctx); err != nil {
		return txStatuses, "", fmt.Errorf("failed to review known tx statuses: %w", err)
	}

	return txStatuses, firstUnstarted, nil
}

// proofOutcome is what proving one candidate gave; started is false for a candidate the run
// never got to.
type proofOutcome struct {
	status  wdk.TxSynchronizedStatus
	proven  bool
	err     error
	started bool
}

// proveTxs proves the candidates in order with up to proofConcurrency merkle path lookups in
// flight. It returns the proven statuses in candidate order and the txIDs that got no usable
// proof. After the first error, or once ctx is done, no further candidate is started; the
// statuses proven by then are returned with the error, since each one is already committed as
// mined. Once the run's time budget is spent it stops starting candidates too, but finishes
// normally: firstUnstarted names the first candidate it did not get to.
func (s *synchronizeTxStatuses) proveTxs(ctx context.Context, txsToSync []*entity.KnownTxForStatusSync, heightForCheck uint, lookups statusLookups) (_ []wdk.TxSynchronizedStatus, failedAttempts []string, firstUnstarted string, _ error) {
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
		if hasBudget && s.now().After(budgetEnd) {
			<-slots
			firstUnstarted = txToSync.TxID
			s.logger.InfoContext(ctx, "run time budget spent, the next run continues the backlog",
				logging.Number("started", i), logging.Number("candidates", len(txsToSync)))
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			status, proven, err := s.proveTx(ctx, txToSync, heightForCheck, lookups)
			if err != nil {
				failed.Store(true)
			}
			outcomes[i] = proofOutcome{status: status, proven: proven, err: err, started: true}
		})
	}
	wg.Wait()

	var txStatuses []wdk.TxSynchronizedStatus
	var firstErr error
	for i, outcome := range outcomes {
		switch {
		case !outcome.started:
		case outcome.err != nil:
			if firstErr == nil {
				firstErr = outcome.err
			}
		case outcome.proven:
			txStatuses = append(txStatuses, outcome.status)
		default:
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

// lookupBudgetEnd returns the time after which a run starts no more merkle path lookups:
// syncRunBudgetShare of the time left until the ctx deadline. ok is false without a deadline.
func (s *synchronizeTxStatuses) lookupBudgetEnd(ctx context.Context) (end time.Time, ok bool) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return time.Time{}, false
	}
	start := s.now()
	return start.Add(time.Duration(float64(deadline.Sub(start)) * syncRunBudgetShare)), true
}

// findTxsReadyForSync pages through the txs due for a proof check past the after cursor, oldest
// first, up to MaxTxsPerRun of them. reachedEnd reports that no more overdue txs follow.
func (s *synchronizeTxStatuses) findTxsReadyForSync(ctx context.Context, statuses []wdk.ProvenTxReqStatus, broadcastBefore *time.Time, after *entity.KnownTxSyncCursor) (_ []*entity.KnownTxForStatusSync, reachedEnd bool, _ error) {
	maxTxs := must.ConvertToIntFromUnsigned(s.syncTxStatusesConfig.EffectiveMaxTxsPerRun())

	var txsToSync []*entity.KnownTxForStatusSync
	for len(txsToSync) < maxTxs {
		limit := min(syncTxStatusesPerPage, maxTxs-len(txsToSync))
		txsPage, err := s.provenTxRepo.FindKnownTxIDsReadyForStatusSync(ctx, statuses, s.reorgReproveDelay, broadcastBefore, after, limit)
		if err != nil {
			return nil, false, fmt.Errorf("provenTxRepo.FindKnownTxIDsReadyForStatusSync failed: %w", err)
		}

		txsToSync = append(txsToSync, txsPage...)

		if len(txsPage) < limit {
			metrics.RecordOverdueProofTxs(ctx, len(txsToSync))
			return txsToSync, true, nil
		}

		after = txsPage[len(txsPage)-1].CursorOf()
	}
	metrics.RecordOverdueProofTxs(ctx, len(txsToSync))

	return txsToSync, false, nil
}

// finishWithoutSync ends a run that has no proof to check; the failure review still runs.
func (s *synchronizeTxStatuses) finishWithoutSync(ctx context.Context) error {
	if err := s.reviewKnownTxStatuses(ctx); err != nil {
		return fmt.Errorf("failed to review known tx statuses: %w", err)
	}

	return nil
}

// statusLookups holds what the emitted status updates need besides the tx itself.
type statusLookups struct {
	references map[string]string
	labels     map[string][]string
}

func (s *synchronizeTxStatuses) loadStatusLookups(ctx context.Context, txIDs []string) (statusLookups, error) {
	references, err := s.transactionRepo.FindReferencesByTxIDs(ctx, txIDs)
	if err != nil {
		return statusLookups{}, fmt.Errorf("failed to find references for txIDs: %w", err)
	}

	labels, err := s.transactionRepo.GetLabelsForTxIDs(ctx, txIDs)
	if err != nil {
		return statusLookups{}, fmt.Errorf("failed to find labels for txIDs: %w", err)
	}

	return statusLookups{references: references, labels: labels}, nil
}

// proveTx polls the merkle path of one candidate and, when it is mined, stores the proof. It
// reports proven=false (and no error) when there is no usable proof yet, so the caller counts a
// failed attempt.
func (s *synchronizeTxStatuses) proveTx(ctx context.Context, txToSync *entity.KnownTxForStatusSync, heightForCheck uint, lookups statusLookups) (status wdk.TxSynchronizedStatus, proven bool, err error) {
	s.logger.DebugContext(ctx, "synchronizing", slog.String("txID", txToSync.TxID), slog.Uint64("attempts", txToSync.Attempts))

	merkleResult, err := s.services.MerklePath(ctx, txToSync.TxID)
	if err != nil && !errors.Is(err, wdk.ErrNotFoundError) {
		metrics.RecordManualProofCheck(ctx, metrics.ProofCheckError)
		s.logger.WarnContext(
			ctx,
			"failed to get merkle path for transaction",
			slog.Any("err", err),
			slog.String("txID", txToSync.TxID),
			slog.Uint64("attempts", txToSync.Attempts),
			slog.String("status", string(txToSync.Status)),
			slog.Any("height", heightForCheck),
		)

		return wdk.TxSynchronizedStatus{}, false, nil
	}

	if err != nil || merkleResult.BlockHeader == nil || merkleResult.MerklePath == nil {
		metrics.RecordManualProofCheck(ctx, metrics.ProofCheckNotFound)
		s.logger.DebugContext(
			ctx,
			"merkle path result is empty, this may be normal if the transaction is not yet mined",
			slog.String("txID", txToSync.TxID),
			slog.String("status", string(txToSync.Status)),
			slog.Any("height", heightForCheck),
		)

		return wdk.TxSynchronizedStatus{}, false, nil
	}

	merkleRoot, onMainChain, err := mainChainRoot(ctx, s.services, txToSync.TxID, merkleResult)
	if err != nil {
		metrics.RecordManualProofCheck(ctx, metrics.ProofCheckError)
		s.logger.WarnContext(ctx, "failed to check the proof against the main chain", slog.Any("err", err), slog.String("txID", txToSync.TxID))

		return wdk.TxSynchronizedStatus{}, false, nil
	}
	if !onMainChain {
		metrics.RecordManualProofCheck(ctx, metrics.ProofCheckOffMainChain)
		s.logger.WarnContext(
			ctx,
			"ignoring a proof from a block that is not on the main chain",
			slog.String("txID", txToSync.TxID),
			slog.Uint64("blockHeight", uint64(merkleResult.MerklePath.BlockHeight)),
			slog.String("blockHash", merkleResult.BlockHeader.Hash),
			slog.String("merkleRoot", merkleRoot),
		)

		return wdk.TxSynchronizedStatus{}, false, nil
	}

	metrics.RecordManualProofCheck(ctx, metrics.ProofCheckFound)

	s.storeLock.Lock()
	defer s.storeLock.Unlock()

	transactionIDs, err := s.transactionRepo.FindTransactionIDsByTxID(ctx, txToSync.TxID)
	if err != nil {
		return wdk.TxSynchronizedStatus{}, false, fmt.Errorf("failed to find transaction IDs by txID %s: %w", txToSync.TxID, err)
	}

	notes := slices.Map(transactionIDs, func(transactionID uint) history.Builder {
		return history.NewBuilder().NotifyTxOfProof(transactionID)
	})

	err = s.provenTxRepo.UpdateKnownTxAsMined(ctx, &entity.KnownTxAsMined{
		TxID:        txToSync.TxID,
		BlockHeight: merkleResult.BlockHeader.Height,
		MerklePath:  merkleResult.MerklePath.Bytes(),
		BlockHash:   merkleResult.BlockHeader.Hash,
		MerkleRoot:  merkleRoot,
		Notes:       notes,
	})
	if err != nil {
		return wdk.TxSynchronizedStatus{}, false, fmt.Errorf("failed to update proven txs as mined: %w", err)
	}
	metrics.RecordProofApplied(ctx, metrics.ProofSourceManual)

	return wdk.TxSynchronizedStatus{
		TxID:        txToSync.TxID,
		Status:      wdk.ProvenTxStatusCompleted,
		Reference:   lookups.references[txToSync.TxID],
		BlockHeight: merkleResult.BlockHeader.Height,
		BlockHash:   merkleResult.BlockHeader.Hash,
		MerklePath:  merkleResult.MerklePath,
		MerkleRoot:  merkleRoot,
		Labels:      lookups.labels[txToSync.TxID],
	}, true, nil
}

// applyAttemptsAndTimeouts counts the failed proof attempts, then lets ApplyProofTimeouts move
// the txs that ran out of attempts on, and returns the status updates that produced.
func (s *synchronizeTxStatuses) applyAttemptsAndTimeouts(ctx context.Context, failedAttempts []string, statuses []wdk.ProvenTxReqStatus, lookups statusLookups) ([]wdk.TxSynchronizedStatus, error) {
	if err := s.provenTxRepo.IncreaseKnownTxAttemptsForTxIDs(ctx, failedAttempts); err != nil {
		return nil, fmt.Errorf("failed to increase attempts for txs: %w", err)
	}

	updatedTxs, err := s.provenTxRepo.ApplyProofTimeouts(
		ctx,
		s.syncTxStatusesConfig.MaxAttempts,
		s.syncTxStatusesConfig.MaxRebroadcastAttempts,
		statuses,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to apply proof timeouts for txs above attempts: %w", err)
	}

	updates := make([]wdk.TxSynchronizedStatus, 0, len(updatedTxs))
	for _, updatedTx := range updatedTxs {
		updates = append(updates, wdk.TxSynchronizedStatus{
			TxID:      updatedTx.TxID,
			Status:    updatedTx.Status,
			Reference: lookups.references[updatedTx.TxID],
			Labels:    lookups.labels[updatedTx.TxID],
		})
	}

	return updates, nil
}

func (s *synchronizeTxStatuses) reviewKnownTxStatuses(ctx context.Context) error {
	terminalFailureStatuses := []wdk.ProvenTxReqStatus{
		wdk.ProvenTxStatusInvalid,
		wdk.ProvenTxStatusDoubleSpend,
	}

	for range reviewKnownTxStatusesMaxPages {
		failedKnownTxs, err := s.provenTxRepo.FindKnownTxIDsByStatusesNeedingFailureReview(
			ctx,
			terminalFailureStatuses,
			reviewKnownTxStatusesPerPage,
		)
		if err != nil {
			return fmt.Errorf("failed to find terminal failed known txs needing review: %w", err)
		}

		if len(failedKnownTxs) == 0 {
			return nil
		}

		for _, failedTx := range failedKnownTxs {
			err := s.uow.Do(ctx, func(txCtx context.Context, repos Providers) error {
				transactionIDs, uowErr := repos.TransactionsRepo().FindTransactionIDsByTxID(txCtx, failedTx.TxID)
				if uowErr != nil {
					return fmt.Errorf("failed to find transaction IDs for terminal failed tx %s: %w", failedTx.TxID, uowErr)
				}

				for _, transactionID := range transactionIDs {
					if uowErr := repos.TransactionsRepo().UpdateTransactionStatusByID(txCtx, transactionID, wdk.TxStatusFailed); uowErr != nil {
						return fmt.Errorf("failed to set failed transaction status for tx %s: %w", failedTx.TxID, uowErr)
					}

					// Spent inputs are intentionally NOT restored to spendable here: a
					// terminal invalid/double-spend verdict can be a false positive, and
					// re-spending an input that's actually still valid risks a real double
					// spend. Losing access to the input is safer than that.
					if uowErr := repos.OutputRepo().MarkCreatedOutputsAsNotSpendable(txCtx, transactionID); uowErr != nil {
						return fmt.Errorf("failed to mark created outputs as not spendable for terminal failed tx %s: %w", failedTx.TxID, uowErr)
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
		}

		if len(failedKnownTxs) < reviewKnownTxStatusesPerPage {
			return nil
		}
	}

	return nil
}
