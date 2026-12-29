package actions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const (
	syncTestHeight    = uint(850_000)
	syncTestBlockHash = "tip-hash"
)

var errSyncBoom = errors.New("boom")

// syncKnownTxRepo is the knownTxRepo of the status sync. Every step records itself so tests can
// pin the order the steps run in.
type syncKnownTxRepo struct {
	KnownTxRepo // embed interface; unimplemented methods panic if unexpectedly called

	rec *callRecorder

	// candidatePages returns the page of candidates for the n-th (0-based) find call. Like the
	// database, the find call returns at most the limit of them.
	candidatePages func(call int) []*entity.KnownTxForStatusSync
	// candidatePagesAfter, when set, replaces candidatePages and answers by cursor, like the
	// database does.
	candidatePagesAfter func(after *entity.KnownTxSyncCursor) []*entity.KnownTxForStatusSync
	findCalls           int
	findAfters          []*entity.KnownTxSyncCursor
	findLimits          []int
	findStatuses        [][]wdk.ProvenTxReqStatus
	findErr             error

	// minedMu guards mined: proofs can be stored concurrently.
	minedMu     sync.Mutex
	mined       []*entity.KnownTxAsMined
	minedErrFor map[string]error

	attemptBumps [][]string
	attemptsErr  error

	timeoutResult []models.KnownTx
	timeoutArgs   []syncTimeoutArgs
	timeoutErr    error

	// reviewPages returns the page of failed txs for the n-th (0-based) review call.
	reviewPages  func(call int) []*entity.KnownTxForStatusSync
	reviewCalls  int
	reviewLimits []int
	reviewStatus [][]wdk.ProvenTxReqStatus
	reviewErr    error
}

type syncTimeoutArgs struct {
	attempts, maxRebroadcastAttempts uint64
	statuses                         []wdk.ProvenTxReqStatus
}

func (r *syncKnownTxRepo) FindKnownTxIDsReadyForStatusSync(_ context.Context, statuses []wdk.ProvenTxReqStatus, _ time.Duration, _ *time.Time, after *entity.KnownTxSyncCursor, limit int) ([]*entity.KnownTxForStatusSync, error) {
	r.rec.record("find")
	r.findStatuses = append(r.findStatuses, statuses)
	r.findAfters = append(r.findAfters, after)
	r.findLimits = append(r.findLimits, limit)
	call := r.findCalls
	r.findCalls++
	if r.findErr != nil {
		return nil, r.findErr
	}
	var page []*entity.KnownTxForStatusSync
	switch {
	case r.candidatePagesAfter != nil:
		page = r.candidatePagesAfter(after)
	case r.candidatePages != nil:
		page = r.candidatePages(call)
	default:
		return nil, nil
	}
	if limit > 0 && len(page) > limit {
		page = page[:limit]
	}
	return page, nil
}

func (r *syncKnownTxRepo) UpdateKnownTxAsMined(_ context.Context, mined *entity.KnownTxAsMined) error {
	r.rec.record("mined:" + mined.TxID)
	r.minedMu.Lock()
	defer r.minedMu.Unlock()
	if err := r.minedErrFor[mined.TxID]; err != nil {
		return err
	}
	r.mined = append(r.mined, mined)
	return nil
}

// minedTxIDs lists the stored proofs by txID, sorted: concurrent proving stores them in any order.
func (r *syncKnownTxRepo) minedTxIDs() []string {
	r.minedMu.Lock()
	defer r.minedMu.Unlock()
	txIDs := make([]string, 0, len(r.mined))
	for _, mined := range r.mined {
		txIDs = append(txIDs, mined.TxID)
	}
	slices.Sort(txIDs)
	return txIDs
}

func (r *syncKnownTxRepo) IncreaseKnownTxAttemptsForTxIDs(_ context.Context, txIDs []string) error {
	r.rec.record("attempts")
	r.attemptBumps = append(r.attemptBumps, txIDs)
	return r.attemptsErr
}

func (r *syncKnownTxRepo) ApplyProofTimeouts(_ context.Context, attempts, maxRebroadcastAttempts uint64, statuses []wdk.ProvenTxReqStatus) ([]models.KnownTx, error) {
	r.rec.record("timeouts")
	r.timeoutArgs = append(r.timeoutArgs, syncTimeoutArgs{attempts, maxRebroadcastAttempts, statuses})
	return r.timeoutResult, r.timeoutErr
}

func (r *syncKnownTxRepo) FindKnownTxIDsByStatusesNeedingFailureReview(_ context.Context, statuses []wdk.ProvenTxReqStatus, limit int) ([]*entity.KnownTxForStatusSync, error) {
	r.rec.record("review")
	r.reviewStatus = append(r.reviewStatus, statuses)
	r.reviewLimits = append(r.reviewLimits, limit)
	call := r.reviewCalls
	r.reviewCalls++
	if r.reviewErr != nil {
		return nil, r.reviewErr
	}
	if r.reviewPages == nil {
		return nil, nil
	}
	return r.reviewPages(call), nil
}

// syncTxRepo is the transactionRepo of the status sync, also used inside the unit of work of the
// failure review.
type syncTxRepo struct {
	TransactionsRepo // embed interface; unimplemented methods panic if unexpectedly called

	references map[string]string
	labels     map[string][]string
	ids        map[string][]uint

	referenceLookups [][]string
	referencesErr    error
	labelsErr        error
	idsErrFor        map[string]error

	failedTransactionIDs []uint
	statusUpdateErr      error
}

func (r *syncTxRepo) FindReferencesByTxIDs(_ context.Context, txIDs []string) (map[string]string, error) {
	r.referenceLookups = append(r.referenceLookups, txIDs)
	return r.references, r.referencesErr
}

func (r *syncTxRepo) GetLabelsForTxIDs(_ context.Context, _ []string) (map[string][]string, error) {
	return r.labels, r.labelsErr
}

func (r *syncTxRepo) FindTransactionIDsByTxID(_ context.Context, txID string) ([]uint, error) {
	if err := r.idsErrFor[txID]; err != nil {
		return nil, err
	}
	return r.ids[txID], nil
}

func (r *syncTxRepo) UpdateTransactionStatusByID(_ context.Context, transactionID uint, status wdk.TxStatus, _ ...wdk.TxStatus) error {
	if r.statusUpdateErr != nil {
		return r.statusUpdateErr
	}
	if status == wdk.TxStatusFailed {
		r.failedTransactionIDs = append(r.failedTransactionIDs, transactionID)
	}
	return nil
}

// syncOutputRepo records what the failure review does to outputs. restored must stay empty: the
// spent inputs of a failed tx are never made spendable again.
type syncOutputRepo struct {
	OutputRepo // embed interface; unimplemented methods panic if unexpectedly called

	notSpendable []uint
	restored     []uint
	markErr      error
}

func (r *syncOutputRepo) MarkCreatedOutputsAsNotSpendable(_ context.Context, transactionID uint) error {
	if r.markErr != nil {
		return r.markErr
	}
	r.notSpendable = append(r.notSpendable, transactionID)
	return nil
}

func (r *syncOutputRepo) RecreateSpentOutputs(_ context.Context, spendingTransactionID uint) error {
	r.restored = append(r.restored, spendingTransactionID)
	return nil
}

type syncKeyValueRepo struct {
	data   map[string][]byte
	getErr error
	// getErrFor and setErrFor fail the access to single keys.
	getErrFor map[string]error
	setErrFor map[string]error
}

func (r *syncKeyValueRepo) Get(_ context.Context, key string) ([]byte, bool, error) {
	if r.getErr != nil {
		return nil, false, r.getErr
	}
	if err := r.getErrFor[key]; err != nil {
		return nil, false, err
	}
	value, ok := r.data[key]
	return value, ok, nil
}

func (r *syncKeyValueRepo) Set(_ context.Context, key string, value []byte) error {
	if err := r.setErrFor[key]; err != nil {
		return err
	}
	r.data[key] = value
	return nil
}

type syncMerkleReply struct {
	result *wdk.MerklePathResult
	err    error
}

type syncServices struct {
	wdk.Services // embed interface; unimplemented methods panic if unexpectedly called

	rec *callRecorder

	details     []wdk.TxStatusDetail
	statusErr   error
	statusCalls [][]string

	merkle       map[string]syncMerkleReply
	onMerklePath func(txID string)

	// orphanedRoots are merkle roots of blocks that are not on the main chain (by root hex);
	// rootErr makes the main-chain check itself fail.
	orphanedRoots map[string]bool
	rootErr       error

	// hangs holds the txs whose merkle path lookup only returns once its ctx is done.
	hangs map[string]bool
	// hangsAfterNotFound holds the hanging txs whose error then also carries a not-found, as when
	// one provider answered "not found" before the next one was cut off.
	hangsAfterNotFound map[string]bool

	rootMu    sync.Mutex
	rootCalls int
}

func (s *syncServices) IsValidRootForHeight(_ context.Context, root *chainhash.Hash, _ uint32) (bool, error) {
	s.rootMu.Lock()
	s.rootCalls++
	s.rootMu.Unlock()
	if s.rootErr != nil {
		return false, s.rootErr
	}
	return !s.orphanedRoots[root.String()], nil
}

func (s *syncServices) rootCallCount() int {
	s.rootMu.Lock()
	defer s.rootMu.Unlock()
	return s.rootCalls
}

func (s *syncServices) GetStatusForTxIDs(_ context.Context, txIDs []string) (*wdk.GetStatusForTxIDsResult, error) {
	s.rec.record("depth")
	s.statusCalls = append(s.statusCalls, txIDs)
	if s.statusErr != nil {
		return nil, s.statusErr
	}
	return &wdk.GetStatusForTxIDsResult{Status: wdk.GetStatusSuccess, Results: s.details}, nil
}

func (s *syncServices) MerklePath(ctx context.Context, txID string) (*wdk.MerklePathResult, error) {
	s.rec.record("merkle:" + txID)
	if s.onMerklePath != nil {
		s.onMerklePath(txID)
	}
	if s.hangs[txID] {
		<-ctx.Done()
		if s.hangsAfterNotFound[txID] {
			return nil, fmt.Errorf("merkle path lookup for %s: %w", txID, errors.Join(wdk.ErrNotFoundError, ctx.Err()))
		}
		return nil, fmt.Errorf("merkle path lookup for %s: %w", txID, ctx.Err())
	}
	reply, ok := s.merkle[txID]
	if !ok {
		return nil, wdk.ErrNotFoundError
	}
	return reply.result, reply.err
}

type syncProviders struct {
	Providers // embed interface; unimplemented methods panic if unexpectedly called

	txRepo     *syncTxRepo
	outputRepo *syncOutputRepo
}

func (p syncProviders) TransactionsRepo() TransactionsRepo { return p.txRepo }
func (p syncProviders) OutputRepo() OutputRepo             { return p.outputRepo }

type syncUow struct {
	providers syncProviders
	err       error
}

func (u syncUow) Do(ctx context.Context, fn func(ctx context.Context, p Providers) error) error {
	if u.err != nil {
		return u.err
	}
	return fn(ctx, u.providers)
}

type syncFixture struct {
	sync     *synchronizeTxStatuses
	rec      *callRecorder
	cfg      defs.SynchronizeTxStatuses
	knownTx  *syncKnownTxRepo
	txRepo   *syncTxRepo
	outputs  *syncOutputRepo
	services *syncServices
	kv       *syncKeyValueRepo
	uow      *syncUow
}

func newSyncFixture(t *testing.T) *syncFixture {
	t.Helper()

	rec := &callRecorder{}
	cfg := defs.SynchronizeTxStatuses{
		MaxAttempts:            7,
		MaxRebroadcastAttempts: 3,
		CheckNoSendPeriodHours: 24,
		BlocksDelay:            2,
	}
	knownTx := &syncKnownTxRepo{rec: rec, minedErrFor: map[string]error{}}
	txRepo := &syncTxRepo{
		references: map[string]string{},
		labels:     map[string][]string{},
		ids:        map[string][]uint{},
		idsErrFor:  map[string]error{},
	}
	outputs := &syncOutputRepo{}
	services := &syncServices{rec: rec, merkle: map[string]syncMerkleReply{}, orphanedRoots: map[string]bool{}, hangs: map[string]bool{}, hangsAfterNotFound: map[string]bool{}}
	// A recent no-send check keeps the statuses to the plain statusesReadyToSync.
	kv := &syncKeyValueRepo{data: map[string][]byte{noSendLastCheck: []byte(time.Now().Format(time.RFC3339))}}
	uow := &syncUow{providers: syncProviders{txRepo: txRepo, outputRepo: outputs}}

	sync := newSynchronizeTxStatuses(
		logging.NewTestLogger(t), cfg, 0, services, knownTx, kv, txRepo, outputs, uow,
	)
	// One proof at a time keeps the recorded call order deterministic; the tests of concurrent
	// proving raise it.
	sync.proofConcurrency = 1

	return &syncFixture{
		sync:     sync,
		rec:      rec,
		cfg:      cfg,
		knownTx:  knownTx,
		txRepo:   txRepo,
		outputs:  outputs,
		services: services,
		kv:       kv,
		uow:      uow,
	}
}

// givenCandidates makes the sync find these txs, all on the first page.
func (f *syncFixture) givenCandidates(txIDs ...string) {
	txs := make([]*entity.KnownTxForStatusSync, 0, len(txIDs))
	for i, txID := range txIDs {
		txs = append(txs, syncCandidateAt(txID, i))
	}
	f.knownTx.candidatePages = func(call int) []*entity.KnownTxForStatusSync {
		if call == 0 {
			return txs
		}
		return nil
	}
}

// givenCandidatesOnEveryRun is givenCandidates for every run, not only the first one: each run
// gets the candidates after its cursor, in keyset order, as the repo serves them.
func (f *syncFixture) givenCandidatesOnEveryRun(txIDs ...string) {
	txs := make([]*entity.KnownTxForStatusSync, 0, len(txIDs))
	for i, txID := range txIDs {
		txs = append(txs, syncCandidateAt(txID, i))
	}
	f.knownTx.candidatePagesAfter = func(after *entity.KnownTxSyncCursor) []*entity.KnownTxForStatusSync {
		if after == nil {
			return txs
		}
		var page []*entity.KnownTxForStatusSync
		for _, tx := range txs {
			if tx.CreatedAt.After(after.CreatedAt) || (tx.CreatedAt.Equal(after.CreatedAt) && tx.TxID > after.TxID) {
				page = append(page, tx)
			}
		}
		return page
	}
}

// runWithDeadline runs one pass step from the cursor in which a hanging lookup is cut off after
// about 300 ms, and returns where the next run continues.
//
// The run's clock lags, so to the run most of its time is already spent: 90% of the 87 s + 10 s
// it sees ends 0.3 s from now, while the ctx itself lasts 10 s. With a short ctx deadline
// instead, the 10% left for the bookkeeping is a few ms, which a loaded machine overruns.
func (f *syncFixture) runWithDeadline(t *testing.T, after *entity.KnownTxSyncCursor) *entity.KnownTxSyncCursor {
	t.Helper()
	f.sync.now = func() time.Time { return time.Now().Add(-87 * time.Second) }
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, next, err := f.runFrom(ctx, after)
	require.NoError(t, err)
	return next
}

// givenMined makes the network report the tx deep enough and serve its merkle path, and gives
// the tx two transaction rows, a reference and a label.
func (f *syncFixture) givenMined(txID string, height uint32) {
	depth := int(f.cfg.BlocksDelay) + 1
	f.services.details = append(f.services.details, wdk.TxStatusDetail{
		TxID: txID, Depth: &depth, Status: wdk.ResultStatusForTxIDMined.String(),
	})
	f.services.merkle[txID] = syncMerkleReply{result: syncMinedResult(txID, height)}
	f.txRepo.ids[txID] = []uint{7, 8}
	f.txRepo.references[txID] = "ref-" + txID
	f.txRepo.labels[txID] = []string{"label-" + txID}
}

// givenMinedInOrphanedBlock is givenMined, but the proof's block is not on the main chain.
func (f *syncFixture) givenMinedInOrphanedBlock(txID string, height uint32) {
	f.givenMined(txID, height)
	f.services.orphanedRoots[syncRootOf(txID)] = true
}

// givenMinedTogether is givenMined for txs in one block: their proofs share a merkle root.
// It returns that root. Pass an even number of txs: a one-level path has no sibling for an odd
// last leaf.
func (f *syncFixture) givenMinedTogether(height uint32, txIDs ...string) (root string) {
	isTxID := true
	leaves := make([]*transaction.PathElement, 0, len(txIDs))
	for i, txID := range txIDs {
		leaves = append(leaves, &transaction.PathElement{Offset: uint64(i), Txid: &isTxID, Hash: syncTxHash(txID)})
	}
	path := transaction.NewMerklePath(height, [][]*transaction.PathElement{leaves})
	root, err := path.ComputeRootHex(&txIDs[0])
	if err != nil {
		panic(err)
	}
	for _, txID := range txIDs {
		f.givenMined(txID, height)
		f.services.merkle[txID] = syncMerkleReply{result: &wdk.MerklePathResult{
			Name:        "test",
			MerklePath:  path,
			BlockHeader: &wdk.MerklePathBlockHeader{Height: height, Hash: "hash-block", MerkleRoot: root},
		}}
	}
	return root
}

// givenLookupHangs makes the tx due for a proof, but its merkle path lookup only returns once
// the lookup is cancelled.
func (f *syncFixture) givenLookupHangs(txID string) {
	f.givenConfirmedButUnprovable(txID, syncMerkleReply{err: wdk.ErrNotFoundError})
	f.services.hangs[txID] = true
}

// givenLookupHangsAfterANotFound is givenLookupHangs, but the cancelled lookup's error also
// carries a not-found from a provider asked before the one that hung.
func (f *syncFixture) givenLookupHangsAfterANotFound(txID string) {
	f.givenLookupHangs(txID)
	f.services.hangsAfterNotFound[txID] = true
}

// givenConfirmedButUnprovable makes the network report the tx deep enough, with the given
// answer to the merkle path query.
func (f *syncFixture) givenConfirmedButUnprovable(txID string, reply syncMerkleReply) {
	depth := int(f.cfg.BlocksDelay)
	f.services.details = append(f.services.details, wdk.TxStatusDetail{
		TxID: txID, Depth: &depth, Status: wdk.ResultStatusForTxIDMined.String(),
	})
	f.services.merkle[txID] = reply
}

// givenAbsent makes the network answer NOT_FOUND for the tx.
func (f *syncFixture) givenAbsent(txID string) {
	f.services.details = append(f.services.details, wdk.TxStatusDetail{
		TxID: txID, Status: wdk.ResultStatusForTxIDNotFound.String(),
	})
	f.txRepo.references[txID] = "ref-" + txID
	f.txRepo.labels[txID] = []string{"label-" + txID}
}

// run runs one pass step from the start of the backlog.
func (f *syncFixture) run(ctx context.Context) ([]wdk.TxSynchronizedStatus, error) {
	statuses, _, err := f.sync.doSynchronizeTxStatuses(ctx, syncTestHeight, nil)
	return statuses, err
}

// runFrom runs one pass step from the given cursor and also returns where the next run
// continues (nil once the pass reached the end of the backlog).
func (f *syncFixture) runFrom(ctx context.Context, after *entity.KnownTxSyncCursor) ([]wdk.TxSynchronizedStatus, *entity.KnownTxSyncCursor, error) {
	return f.sync.doSynchronizeTxStatuses(ctx, syncTestHeight, after)
}

// runOnBlock runs the task entry point on the test block.
func (f *syncFixture) runOnBlock(ctx context.Context) ([]wdk.TxSynchronizedStatus, error) {
	return f.sync.synchronizeTxStatusesInternal(ctx, syncTestHeight, syncTestBlockHash)
}

// givenBlockAlreadyChecked records the test block as checked by an earlier pass.
func (f *syncFixture) givenBlockAlreadyChecked(t *testing.T) {
	t.Helper()
	require.NoError(t, f.sync.setLastBlock(t.Context(), syncTestHeight, syncTestBlockHash))
}

// givenPassInProgress stores a pass cursor, as left by a run stopped at the cap.
func (f *syncFixture) givenPassInProgress(t *testing.T, cursor *entity.KnownTxSyncCursor) {
	t.Helper()
	require.NoError(t, f.sync.setPassCursor(t.Context(), cursor))
}

// storedPassCursor reads the pass cursor the runs left behind (nil when no pass is open).
func (f *syncFixture) storedPassCursor(t *testing.T) *entity.KnownTxSyncCursor {
	t.Helper()
	cursor, err := f.sync.getPassCursor(t.Context())
	require.NoError(t, err)
	return cursor
}

func (f *syncFixture) blockMarkedChecked() bool {
	_, marked := f.kv.data[lastBlockKey]
	return marked
}

// givenRunBudgetSpentAfter makes the run's time budget run out once n merkle path lookups have
// been made: the clock jumps past any deadline from then on.
func (f *syncFixture) givenRunBudgetSpentAfter(n int) {
	var mu sync.Mutex
	lookups := 0
	f.services.onMerklePath = func(string) {
		mu.Lock()
		defer mu.Unlock()
		lookups++
	}
	f.sync.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		if lookups >= n {
			return time.Now().Add(24 * time.Hour)
		}
		return time.Now()
	}
}

// givenMerkleLookupsWaitForEachOther lets n merkle path lookups run at once and holds each one
// until n are in flight (or 5 s pass). The returned func reports whether n overlapped.
func (f *syncFixture) givenMerkleLookupsWaitForEachOther(n int) (allOverlapped func() bool) {
	f.sync.proofConcurrency = n

	var (
		mu      sync.Mutex
		started int
	)
	allStarted := make(chan struct{})
	f.services.onMerklePath = func(string) {
		mu.Lock()
		started++
		if started == n {
			close(allStarted)
		}
		mu.Unlock()

		select {
		case <-allStarted:
		case <-time.After(5 * time.Second):
		}
	}

	return func() bool {
		select {
		case <-allStarted:
			return true
		default:
			return false
		}
	}
}

// givenMaxTxsPerRun caps how many candidates one run takes.
func (f *syncFixture) givenMaxTxsPerRun(maxTxs uint) {
	f.cfg.MaxTxsPerRun = maxTxs
	f.sync.syncTxStatusesConfig.MaxTxsPerRun = maxTxs
}

// givenEndlessCandidates makes the repo never run out of candidates: call n returns the
// candidates numbered from n*perPage on (the find call cuts the page to its limit).
func (f *syncFixture) givenEndlessCandidates() {
	f.knownTx.candidatePages = func(call int) []*entity.KnownTxForStatusSync {
		return syncCandidatePage(call*syncTxStatusesPerPage, (call+1)*syncTxStatusesPerPage)
	}
}

// syncCandidatePage returns candidates "tx<from>" .. "tx<to-1>", positioned in that order.
func syncCandidatePage(from, to int) []*entity.KnownTxForStatusSync {
	txs := make([]*entity.KnownTxForStatusSync, 0, to-from)
	for i := from; i < to; i++ {
		txs = append(txs, syncCandidateAt("tx"+strconv.Itoa(i), i))
	}
	return txs
}

// syncCandidateAt returns an unmined candidate at the given position in the sync order.
func syncCandidateAt(txID string, position int) *entity.KnownTxForStatusSync {
	return &entity.KnownTxForStatusSync{
		TxID:      txID,
		Status:    wdk.ProvenTxStatusUnmined,
		Attempts:  1,
		CreatedAt: syncEpoch.Add(time.Duration(position) * time.Second),
	}
}

// syncEpoch is the creation time of the first test candidate.
var syncEpoch = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func syncMinedResult(txID string, height uint32) *wdk.MerklePathResult {
	isTxID := true
	leaf := syncTxHash(txID)
	return &wdk.MerklePathResult{
		Name: "test",
		MerklePath: transaction.NewMerklePath(height, [][]*transaction.PathElement{
			{{Offset: 0, Txid: &isTxID, Hash: leaf}},
		}),
		BlockHeader: &wdk.MerklePathBlockHeader{
			Height:     height,
			Hash:       "hash-" + txID,
			MerkleRoot: syncRootOf(txID),
		},
	}
}

// syncTxHash parses a short test txID ("a") as a hash, so the test proof really contains the tx.
func syncTxHash(txID string) *chainhash.Hash {
	hash, err := chainhash.NewHashFromHex(txID)
	if err != nil {
		panic(fmt.Sprintf("test txID %q is not hex: %v", txID, err))
	}
	return hash
}

// syncRootOf is the merkle root of the test proof of txID: a block whose only tx it is, so the
// root is the txID itself.
func syncRootOf(txID string) string {
	return syncTxHash(txID).String()
}

func syncTxIDs(statuses []wdk.TxSynchronizedStatus) []string {
	txIDs := make([]string, 0, len(statuses))
	for _, status := range statuses {
		txIDs = append(txIDs, status.TxID)
	}
	return txIDs
}
