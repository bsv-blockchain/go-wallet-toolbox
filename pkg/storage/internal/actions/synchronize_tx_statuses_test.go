package actions

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestDoSynchronizeTxStatuses_NothingToSync(t *testing.T) {
	// given:
	f := newSyncFixture(t)

	// when:
	statuses, err := f.run(t.Context())

	// then: nothing is asked of the network, but the failure review still runs
	require.NoError(t, err)
	assert.Empty(t, statuses)
	assert.Equal(t, []string{"find", "review"}, f.rec.snapshot())
}

func TestDoSynchronizeTxStatuses_NothingToSyncStillFailsOnReviewError(t *testing.T) {
	// given:
	f := newSyncFixture(t)
	f.knownTx.reviewErr = errSyncBoom

	// when:
	statuses, err := f.run(t.Context())

	// then:
	require.ErrorIs(t, err, errSyncBoom)
	require.ErrorContains(t, err, "failed to review known tx statuses")
	assert.Nil(t, statuses)
}

func TestDoSynchronizeTxStatuses_NothingConfirmedDeepEnough(t *testing.T) {
	shallow := 0
	tests := map[string]struct {
		arrange func(f *syncFixture)
	}{
		"every candidate is below the required depth": {
			arrange: func(f *syncFixture) {
				f.services.details = []wdk.TxStatusDetail{{TxID: "a", Depth: &shallow, Status: wdk.ResultStatusForTxIDKnown.String()}}
			},
		},
		"the network gave no depth for the candidate": {
			arrange: func(f *syncFixture) {
				f.services.details = []wdk.TxStatusDetail{{TxID: "a", Status: wdk.ResultStatusForTxIDKnown.String()}}
			},
		},
		"the status service is unavailable": {
			arrange: func(f *syncFixture) { f.services.statusErr = errSyncBoom },
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// given:
			f := newSyncFixture(t)
			f.givenCandidates("a")
			test.arrange(f)

			// when:
			statuses, err := f.run(t.Context())

			// then: no proof is polled and no attempt is counted, but the review runs
			require.NoError(t, err)
			assert.Empty(t, statuses)
			assert.Equal(t, []string{"find", "depth", "review"}, f.rec.snapshot())
			assert.Empty(t, f.txRepo.referenceLookups)
		})
	}
}

func TestDoSynchronizeTxStatuses_ProvesMinedTx(t *testing.T) {
	// given:
	f := newSyncFixture(t)
	f.givenCandidates("a")
	f.givenMined("a", 850_001)

	// when:
	statuses, err := f.run(t.Context())

	// then: the tx is reported as completed with its proof, reference and labels
	require.NoError(t, err)
	mined := f.services.merkle["a"].result
	assert.Equal(t, []wdk.TxSynchronizedStatus{{
		TxID:        "a",
		Status:      wdk.ProvenTxStatusCompleted,
		Reference:   "ref-a",
		BlockHeight: 850_001,
		BlockHash:   "hash-a",
		MerkleRoot:  syncRootOf("a"),
		MerklePath:  mined.MerklePath,
		Labels:      []string{"label-a"},
	}}, statuses)

	// and: the same proof is stored, with a note for each transaction row of the tx
	require.Len(t, f.knownTx.mined, 1)
	stored := f.knownTx.mined[0]
	assert.Equal(t, "a", stored.TxID)
	assert.Equal(t, uint32(850_001), stored.BlockHeight)
	assert.Equal(t, "hash-a", stored.BlockHash)
	assert.Equal(t, syncRootOf("a"), stored.MerkleRoot)
	assert.Equal(t, mined.MerklePath.Bytes(), stored.MerklePath)
	assert.Len(t, stored.Notes, 2)
}

// A proof is only as good as its block: a block that lost a reorg still has a valid-looking
// merkle path (and a provider may keep reporting it), but its txs are not on the chain.
func TestDoSynchronizeTxStatuses_RejectsProofsFromBlocksOffTheMainChain(t *testing.T) {
	// given: one tx mined on the main chain, one only in an orphaned block
	f := newSyncFixture(t)
	f.givenCandidates("a", "b")
	f.givenMined("a", 850_001)
	f.givenMinedInOrphanedBlock("b", 850_001)

	// when:
	statuses, err := f.run(t.Context())

	// then: only the main-chain proof is stored and reported
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, syncTxIDs(statuses))
	assert.Equal(t, []string{"a"}, f.knownTx.minedTxIDs())

	// and: the orphaned tx counts a failed attempt, so it is requeued for rebroadcast in time
	assert.Equal(t, [][]string{{"b"}}, f.knownTx.attemptBumps)
}

// Lookups already running when the run's time is up must not take the run's bookkeeping down
// with them: a lookup the run had to cut off is not an attempt, and the rest is still saved.
func TestDoSynchronizeTxStatuses_ALookupCutOffAtTheDeadlineKeepsTheRunsBookkeeping(t *testing.T) {
	// given: four txs proved at once; the lookup of "b" never returns by itself
	f := newSyncFixture(t)
	f.sync.proofConcurrency = 4
	f.givenCandidates("a", "b", "c", "d")
	f.givenConfirmedButUnprovable("a", syncMerkleReply{err: wdk.ErrNotFoundError})
	f.givenLookupHangs("b")
	f.givenConfirmedButUnprovable("c", syncMerkleReply{err: wdk.ErrNotFoundError})
	f.givenMined("d", 850_004)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	// when:
	statuses, next, err := f.runFrom(ctx, nil)

	// then: the run ends normally, with the proof it found
	require.NoError(t, err)
	assert.Equal(t, []string{"d"}, syncTxIDs(statuses))

	// and: the finished lookup before the cut-off one counts its attempt; the cut-off one and
	// those after it do not, since the next run checks them again
	assert.Equal(t, [][]string{{"a"}}, f.knownTx.attemptBumps)

	// and: the next run continues with the cut-off tx
	assert.Equal(t, syncCandidateAt("a", 0).CursorOf(), next)

	// and: the steps after proving still run
	assert.Len(t, f.knownTx.timeoutArgs, 1)
	assert.Equal(t, 1, f.knownTx.reviewCalls)
}

// The services join the errors of the providers they tried: a "not found" from an earlier
// provider must not turn a lookup the run cut off into a failed attempt.
func TestDoSynchronizeTxStatuses_ACutOffLookupIsNotFoundOnlyByItsOwnAnswer(t *testing.T) {
	// given: the lookup of "b" hangs after another provider said it does not know the tx
	f := newSyncFixture(t)
	f.sync.proofConcurrency = 2
	f.givenCandidates("a", "b")
	f.givenConfirmedButUnprovable("a", syncMerkleReply{err: wdk.ErrNotFoundError})
	f.givenLookupHangsAfterANotFound("b")

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	// when:
	_, next, err := f.runFrom(ctx, nil)

	// then: "b" is left to the next run, not counted as a failed attempt
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a"}}, f.knownTx.attemptBumps)
	assert.Equal(t, syncCandidateAt("a", 0).CursorOf(), next)
}

// A lookup slower than the run's budget is cut off and not counted, and the next run starts
// with it again. When that is the run's first candidate every time, the pass would never move:
// after syncMaxStalledRuns runs in a row it counts as a failed attempt and the pass moves on.
func TestDoSynchronizeTxStatuses_GivesUpOnAFirstCandidateCutOffRunAfterRun(t *testing.T) {
	// given: the lookup of the first candidate never returns by itself
	f := newSyncFixture(t)
	f.sync.proofConcurrency = 2
	f.givenCandidatesOnEveryRun("a", "b")
	f.givenLookupHangs("a")
	f.givenConfirmedButUnprovable("b", syncMerkleReply{err: wdk.ErrNotFoundError})

	// when: the runs before the limit
	var cursor *entity.KnownTxSyncCursor
	for range syncMaxStalledRuns - 1 {
		cursor = f.runWithDeadline(t, cursor)
	}

	// then: each one stays at the start of the pass and counts nothing
	assert.Equal(t, &entity.KnownTxSyncCursor{}, cursor)
	for _, bumped := range f.knownTx.attemptBumps {
		assert.Empty(t, bumped)
	}

	// when: the run that reaches the limit
	next := f.runWithDeadline(t, cursor)

	// then: the stalled tx counts a failed attempt, so it is requeued in time, and the pass ends
	assert.Equal(t, []string{"a", "b"}, f.knownTx.attemptBumps[len(f.knownTx.attemptBumps)-1])
	assert.Nil(t, next)
}

func TestDoSynchronizeTxStatuses_ARunThatMovesOnResetsTheStalledCount(t *testing.T) {
	// given: the first candidate is cut off one run short of the limit
	f := newSyncFixture(t)
	f.sync.proofConcurrency = 2
	f.givenCandidatesOnEveryRun("a", "b")
	f.givenLookupHangs("a")
	f.givenConfirmedButUnprovable("b", syncMerkleReply{err: wdk.ErrNotFoundError})
	var cursor *entity.KnownTxSyncCursor
	for range syncMaxStalledRuns - 1 {
		cursor = f.runWithDeadline(t, cursor)
	}

	// and: then a run gets past it
	f.services.hangs["a"] = false
	cursor = f.runWithDeadline(t, cursor)
	require.Nil(t, cursor)

	// when: it is cut off again, one run short of the limit
	f.services.hangs["a"] = true
	for range syncMaxStalledRuns - 1 {
		cursor = f.runWithDeadline(t, cursor)
	}

	// then: the count started over, so it is not given up on yet
	assert.Empty(t, f.knownTx.attemptBumps[len(f.knownTx.attemptBumps)-1])
	assert.Equal(t, &entity.KnownTxSyncCursor{}, cursor)
}

func TestDoSynchronizeTxStatuses_AFailedStallEntryAccessOnlyLosesTheCount(t *testing.T) {
	tests := map[string]func(kv *syncKeyValueRepo){
		"the read fails":  func(kv *syncKeyValueRepo) { kv.getErrFor = map[string]error{stalledCandidateKey: errSyncBoom} },
		"the write fails": func(kv *syncKeyValueRepo) { kv.setErrFor = map[string]error{stalledCandidateKey: errSyncBoom} },
		"the entry is corrupt": func(kv *syncKeyValueRepo) {
			kv.data[stalledCandidateKey] = []byte("{")
			kv.setErrFor = map[string]error{stalledCandidateKey: errSyncBoom}
		},
	}
	for name, breakEntry := range tests {
		t.Run(name, func(t *testing.T) {
			// given: a first candidate that is cut off every time
			f := newSyncFixture(t)
			f.givenCandidatesOnEveryRun("a")
			f.givenLookupHangs("a")
			breakEntry(f.kv)

			// when: as many runs as would otherwise give up on it (each must end without an error)
			var cursor *entity.KnownTxSyncCursor
			for range syncMaxStalledRuns {
				cursor = f.runWithDeadline(t, cursor)
			}

			// then: every run did its bookkeeping, and the tx is still not given up on
			assert.Equal(t, make([][]string, syncMaxStalledRuns), f.knownTx.attemptBumps)
			assert.Equal(t, syncMaxStalledRuns, f.knownTx.reviewCalls)
			assert.Equal(t, &entity.KnownTxSyncCursor{}, cursor)
		})
	}
}

// Every tx of a block has the same merkle root, and the chain's answer for it does not change
// within a run, so one run asks once per block.
func TestDoSynchronizeTxStatuses_ChecksEachBlockRootOncePerRun(t *testing.T) {
	// given: four txs proven in the same orphaned block
	f := newSyncFixture(t)
	f.givenCandidatesOnEveryRun("a", "b", "c", "d")
	root := f.givenMinedTogether(850_001, "a", "b", "c", "d")
	f.services.orphanedRoots[root] = true

	// when:
	statuses, err := f.run(t.Context())

	// then: none is stored, all four count an attempt
	require.NoError(t, err)
	assert.Empty(t, statuses)
	assert.Equal(t, [][]string{{"a", "b", "c", "d"}}, f.knownTx.attemptBumps)

	// and: the root was checked once
	assert.Equal(t, 1, f.services.rootCallCount())

	// when: the next run
	_, err = f.run(t.Context())

	// then: it asks again, since a "no" may only mean the chain tracker was behind
	require.NoError(t, err)
	assert.Equal(t, 2, f.services.rootCallCount())
}

func TestDoSynchronizeTxStatuses_RejectsAProofWhoseHeaderDoesNotMatchItsPath(t *testing.T) {
	// given: the provider labels the proof with another height than its merkle path has
	f := newSyncFixture(t)
	f.givenCandidates("a")
	f.givenMined("a", 850_001)
	f.services.merkle["a"].result.BlockHeader.Height = 850_002

	// when:
	statuses, err := f.run(t.Context())

	// then: nothing is stored and the attempt is counted
	require.NoError(t, err)
	assert.Empty(t, statuses)
	assert.Empty(t, f.knownTx.minedTxIDs())
	assert.Equal(t, [][]string{{"a"}}, f.knownTx.attemptBumps)
}

func TestDoSynchronizeTxStatuses_AFailedMainChainCheckStoresNoProof(t *testing.T) {
	// given: the main-chain check cannot be made
	f := newSyncFixture(t)
	f.givenCandidates("a")
	f.givenMined("a", 850_001)
	f.services.rootErr = errSyncBoom

	// when:
	statuses, err := f.run(t.Context())

	// then: the run goes on without storing an unchecked proof
	require.NoError(t, err)
	assert.Empty(t, statuses)
	assert.Empty(t, f.knownTx.minedTxIDs())
	assert.Equal(t, [][]string{{"a"}}, f.knownTx.attemptBumps)
}

func TestDoSynchronizeTxStatuses_RunsStepsInOrder(t *testing.T) {
	// given: one tx that is proven and one that is not
	f := newSyncFixture(t)
	f.givenCandidates("a", "b")
	f.givenMined("a", 850_001)
	f.givenConfirmedButUnprovable("b", syncMerkleReply{err: wdk.ErrNotFoundError})

	// when:
	_, err := f.run(t.Context())

	// then:
	require.NoError(t, err)
	assert.Equal(t, []string{
		"find", "depth", "merkle:a", "mined:a", "merkle:b", "attempts", "timeouts", "review",
	}, f.rec.snapshot())
}

func TestDoSynchronizeTxStatuses_UnprovableTxsAreCountedAsFailedAttempts(t *testing.T) {
	tests := map[string]syncMerkleReply{
		"the merkle path query fails":    {err: errSyncBoom},
		"the proof is not found":         {err: wdk.ErrNotFoundError},
		"the result has no block header": {result: &wdk.MerklePathResult{MerklePath: syncMinedResult("a", 1).MerklePath}},
		"the result has no merkle path":  {result: &wdk.MerklePathResult{BlockHeader: syncMinedResult("a", 1).BlockHeader}},
	}
	for name, reply := range tests {
		t.Run(name, func(t *testing.T) {
			// given: an unprovable tx in front of a provable one
			f := newSyncFixture(t)
			f.givenCandidates("a", "b")
			f.givenConfirmedButUnprovable("a", reply)
			f.givenMined("b", 850_001)

			// when:
			statuses, err := f.run(t.Context())

			// then: the unprovable tx does not stop the run
			require.NoError(t, err)
			assert.Equal(t, []string{"b"}, syncTxIDs(statuses))

			// and: only the unprovable tx is counted as a failed attempt
			assert.Equal(t, [][]string{{"a"}}, f.knownTx.attemptBumps)
			require.Len(t, f.knownTx.mined, 1)
			assert.Equal(t, "b", f.knownTx.mined[0].TxID)
		})
	}
}

func TestDoSynchronizeTxStatuses_AbsentTxsAreCountedAsFailedAttempts(t *testing.T) {
	// given: a candidate the network does not know, next to a provable one
	f := newSyncFixture(t)
	f.givenCandidates("a", "b")
	f.givenAbsent("a")
	f.givenMined("b", 850_001)

	// when:
	statuses, err := f.run(t.Context())

	// then: the absent tx is never polled for a proof
	require.NoError(t, err)
	assert.Equal(t, []string{"b"}, syncTxIDs(statuses))
	assert.NotContains(t, f.rec.snapshot(), "merkle:a")

	// and: it is counted as a failed attempt, so its attempts can reach the timeout
	assert.Equal(t, [][]string{{"a"}}, f.knownTx.attemptBumps)

	// and: its reference and labels are looked up for the status updates that may follow
	assert.Equal(t, [][]string{{"b", "a"}}, f.txRepo.referenceLookups)
}

// A run that stops early leaves the candidates from its stop on to the next run of the same
// pass, so the absent ones among them must not count an attempt now as well as then.
func TestDoSynchronizeTxStatuses_AbsentTxsAfterTheStopAreLeftToTheNextRun(t *testing.T) {
	// given: absent txs before and after the point where the budget runs out
	f := newSyncFixture(t)
	f.givenCandidates("a", "b", "c", "d")
	f.givenAbsent("a")
	f.givenMined("b", 850_001)
	f.givenMined("c", 850_002)
	f.givenAbsent("d")
	f.givenRunBudgetSpentAfter(1)

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	// when:
	statuses, next, err := f.runFrom(ctx, nil)

	// then: the run stops after the first lookup and continues with "c" next time
	require.NoError(t, err)
	assert.Equal(t, []string{"b"}, syncTxIDs(statuses))
	assert.Equal(t, syncCandidateAt("b", 1).CursorOf(), next)

	// and: only the absent tx before the stop counts an attempt; "d" is counted by the next run
	assert.Equal(t, [][]string{{"a"}}, f.knownTx.attemptBumps)
}

func TestDoSynchronizeTxStatuses_OnlyAbsentTxsStillGetAttemptsAndTimeouts(t *testing.T) {
	// given: every candidate is unknown to the network
	f := newSyncFixture(t)
	f.givenCandidates("a")
	f.givenAbsent("a")

	// when:
	statuses, err := f.run(t.Context())

	// then: the run does not stop early
	require.NoError(t, err)
	assert.Empty(t, statuses)
	assert.Equal(t, [][]string{{"a"}}, f.knownTx.attemptBumps)
	assert.Len(t, f.knownTx.timeoutArgs, 1)
}

func TestDoSynchronizeTxStatuses_AppliesProofTimeouts(t *testing.T) {
	// given: tx "c" is unknown to the network and is moved on by the proof timeout
	f := newSyncFixture(t)
	f.givenCandidates("a", "c")
	f.givenMined("a", 850_001)
	f.givenAbsent("c")
	f.knownTx.timeoutResult = []models.KnownTx{{TxID: "c", Status: wdk.ProvenTxStatusUnsent}}

	// when:
	statuses, err := f.run(t.Context())

	// then: the timeout is applied with the configured limits and the statuses used to find the txs
	require.NoError(t, err)
	require.Len(t, f.knownTx.timeoutArgs, 1)
	args := f.knownTx.timeoutArgs[0]
	assert.Equal(t, f.cfg.MaxAttempts, args.attempts)
	assert.Equal(t, f.cfg.MaxRebroadcastAttempts, args.maxRebroadcastAttempts)
	assert.Equal(t, statusesReadyToSync, args.statuses)
	assert.Equal(t, f.knownTx.findStatuses[0], args.statuses)

	// and: its updates follow the proven txs, with reference and labels but no proof
	assert.Equal(t, []wdk.TxSynchronizedStatus{
		{TxID: "a", Status: wdk.ProvenTxStatusCompleted, Reference: "ref-a", BlockHeight: 850_001, BlockHash: "hash-a", MerkleRoot: syncRootOf("a"), MerklePath: f.services.merkle["a"].result.MerklePath, Labels: []string{"label-a"}},
		{TxID: "c", Status: wdk.ProvenTxStatusUnsent, Reference: "ref-c", Labels: []string{"label-c"}},
	}, statuses)
}

func TestDoSynchronizeTxStatuses_AlwaysCountsAttemptsEvenWhenNoneFailed(t *testing.T) {
	// given:
	f := newSyncFixture(t)
	f.givenCandidates("a")
	f.givenMined("a", 850_001)

	// when:
	_, err := f.run(t.Context())

	// then: the bump runs with an empty list, so the timeouts below still see current attempts
	require.NoError(t, err)
	require.Len(t, f.knownTx.attemptBumps, 1)
	assert.Empty(t, f.knownTx.attemptBumps[0])
}

func TestDoSynchronizeTxStatuses_PagesThroughCandidates(t *testing.T) {
	t.Run("stops at the first page that is not full", func(t *testing.T) {
		// given: a cap above the backlog, and two full pages and a short one
		f := newSyncFixture(t)
		f.givenMaxTxsPerRun(5 * syncTxStatusesPerPage)
		f.knownTx.candidatePages = func(call int) []*entity.KnownTxForStatusSync {
			switch call {
			case 0:
				return syncCandidatePage(0, syncTxStatusesPerPage)
			case 1:
				return syncCandidatePage(syncTxStatusesPerPage, 2*syncTxStatusesPerPage)
			default:
				return syncCandidatePage(2*syncTxStatusesPerPage, 2*syncTxStatusesPerPage+3)
			}
		}

		// when:
		_, next, err := f.runFrom(t.Context(), nil)

		// then: all pages reach the depth filter in one call
		require.NoError(t, err)
		assert.Equal(t, 3, f.knownTx.findCalls)
		require.Len(t, f.services.statusCalls, 1)
		assert.Len(t, f.services.statusCalls[0], 2*syncTxStatusesPerPage+3)

		// and: each page continues after the last tx of the one before
		assert.Equal(t, []*entity.KnownTxSyncCursor{
			nil,
			syncCandidateAt("tx"+strconv.Itoa(syncTxStatusesPerPage-1), syncTxStatusesPerPage-1).CursorOf(),
			syncCandidateAt("tx"+strconv.Itoa(2*syncTxStatusesPerPage-1), 2*syncTxStatusesPerPage-1).CursorOf(),
		}, f.knownTx.findAfters)

		// and: the backlog is exhausted, so the pass is over
		assert.Nil(t, next)
	})

	t.Run("an empty last page ends the backlog", func(t *testing.T) {
		// given: exactly one full page
		f := newSyncFixture(t)
		f.givenMaxTxsPerRun(5 * syncTxStatusesPerPage)
		f.knownTx.candidatePages = func(call int) []*entity.KnownTxForStatusSync {
			if call == 0 {
				return syncCandidatePage(0, syncTxStatusesPerPage)
			}
			return nil
		}

		// when:
		_, next, err := f.runFrom(t.Context(), nil)

		// then:
		require.NoError(t, err)
		assert.Equal(t, 2, f.knownTx.findCalls)
		assert.Nil(t, next)
	})

	t.Run("a run continues from the cursor it is given", func(t *testing.T) {
		// given:
		f := newSyncFixture(t)
		f.givenCandidates("a")
		cursor := syncCandidateAt("tx41", 41).CursorOf()

		// when:
		_, _, err := f.runFrom(t.Context(), cursor)

		// then:
		require.NoError(t, err)
		require.NotEmpty(t, f.knownTx.findAfters)
		assert.Equal(t, cursor, f.knownTx.findAfters[0])
	})
}

// A run must fit its time budget (the task interval, ~1 minute). Before the cap a run took up to
// 10,000 txs: the network lookups used up the budget and the run committed nothing, every minute.
func TestDoSynchronizeTxStatuses_CapsCandidatesPerRun(t *testing.T) {
	tests := map[string]struct {
		maxTxs     uint
		wantLimits []int
	}{
		"a cap below one page takes a single short page": {
			maxTxs:     5,
			wantLimits: []int{5},
		},
		"a cap spanning pages cuts the last page to fit": {
			maxTxs:     2*syncTxStatusesPerPage + 500,
			wantLimits: []int{syncTxStatusesPerPage, syncTxStatusesPerPage, 500},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// given: a backlog larger than the cap
			f := newSyncFixture(t)
			f.givenMaxTxsPerRun(test.maxTxs)
			f.givenEndlessCandidates()

			// when:
			_, next, err := f.runFrom(t.Context(), nil)

			// then: only the cap reaches the network
			require.NoError(t, err)
			require.Len(t, f.services.statusCalls, 1)
			assert.Len(t, f.services.statusCalls[0], int(test.maxTxs))

			// and: no page asks for more than what is left of the cap
			assert.Equal(t, test.wantLimits, f.knownTx.findLimits)

			// and: the next run continues after the last tx this run took
			last := int(test.maxTxs) - 1
			assert.Equal(t, syncCandidateAt("tx"+strconv.Itoa(last), last).CursorOf(), next)
		})
	}
}

func TestDoSynchronizeTxStatuses_DefaultCap(t *testing.T) {
	// given: no cap configured
	f := newSyncFixture(t)
	f.givenMaxTxsPerRun(0)
	f.givenEndlessCandidates()

	// when:
	_, next, err := f.runFrom(t.Context(), nil)

	// then: the default cap applies
	require.NoError(t, err)
	require.Len(t, f.services.statusCalls, 1)
	assert.Len(t, f.services.statusCalls[0], int(defs.DefaultMaxTxsPerRun))
	assert.NotNil(t, next)
}

// A slow network must not turn every run into a timeout that commits nothing: the run stops
// starting lookups when most of its budget is spent and finishes normally with what it has.
func TestDoSynchronizeTxStatuses_StopsStartingLookupsWhenTheBudgetIsSpent(t *testing.T) {
	// given: four provable txs and a budget that runs out after the second lookup
	f := newSyncFixture(t)
	f.givenCandidates("a", "b", "c", "d")
	f.givenMined("a", 850_001)
	f.givenMined("b", 850_002)
	f.givenConfirmedButUnprovable("c", syncMerkleReply{err: wdk.ErrNotFoundError})
	f.givenMined("d", 850_004)
	f.givenRunBudgetSpentAfter(2)

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	// when:
	statuses, err := f.run(ctx)

	// then: the run ends normally with the txs it got to
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, syncTxIDs(statuses))
	assert.NotContains(t, f.rec.snapshot(), "merkle:c")

	// and: the txs it never looked up are not counted as failed attempts
	require.Len(t, f.knownTx.attemptBumps, 1)
	assert.Empty(t, f.knownTx.attemptBumps[0])

	// and: the steps after proving still run
	assert.Len(t, f.knownTx.timeoutArgs, 1)
	assert.Equal(t, 1, f.knownTx.reviewCalls)
}

func TestDoSynchronizeTxStatuses_NoDeadlineMeansNoBudgetLimit(t *testing.T) {
	// given: a clock far in the future, but a context without a deadline
	f := newSyncFixture(t)
	f.givenCandidates("a", "b")
	f.givenMined("a", 850_001)
	f.givenMined("b", 850_002)
	f.givenRunBudgetSpentAfter(0)

	// when:
	statuses, err := f.run(t.Context())

	// then: every tx is proven
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, syncTxIDs(statuses))
}

func TestDoSynchronizeTxStatuses_ProvesConcurrently(t *testing.T) {
	// given: four provable txs, proven four at a time, each lookup waiting for the others
	f := newSyncFixture(t)
	txIDs := []string{"a", "b", "c", "d"}
	f.givenCandidates(txIDs...)
	f.givenMined("a", 850_001)
	f.givenMined("b", 850_002)
	f.givenMined("c", 850_003)
	f.givenMined("d", 850_004)
	allOverlapped := f.givenMerkleLookupsWaitForEachOther(len(txIDs))

	// when:
	statuses, err := f.run(t.Context())

	// then: the lookups overlapped
	assert.True(t, allOverlapped(), "merkle path lookups ran one at a time")

	// and: every tx is proven, reported in candidate order
	require.NoError(t, err)
	assert.Equal(t, txIDs, syncTxIDs(statuses))
	assert.Equal(t, txIDs, f.knownTx.minedTxIDs())
}

func TestDoSynchronizeTxStatuses_ConcurrentProofErrorKeepsTheOtherProvenStatuses(t *testing.T) {
	// given: three txs proven at once, the middle one fails to store its proof
	f := newSyncFixture(t)
	f.givenCandidates("a", "b", "c")
	f.givenMined("a", 850_001)
	f.givenMined("b", 850_002)
	f.givenMined("c", 850_003)
	f.knownTx.minedErrFor["b"] = errSyncBoom
	allOverlapped := f.givenMerkleLookupsWaitForEachOther(3)

	// when:
	statuses, err := f.run(t.Context())

	// then: all three were in flight when "b" failed
	assert.True(t, allOverlapped())

	// and: the error is reported with the txs that were committed as mined
	require.ErrorIs(t, err, errSyncBoom)
	require.ErrorContains(t, err, "failed to update proven txs as mined")
	assert.Equal(t, []string{"a", "c"}, syncTxIDs(statuses))
	assert.Equal(t, []string{"a", "c"}, f.knownTx.minedTxIDs())

	// and: nothing after the proving runs
	assert.Empty(t, f.knownTx.attemptBumps)
}

func TestSynchronizeTxStatusesInternal_PassOverTheBacklog(t *testing.T) {
	t.Run("a run that reaches the end of the backlog closes the pass and marks the block", func(t *testing.T) {
		// given:
		f := newSyncFixture(t)
		f.givenCandidates("a")

		// when:
		_, err := f.runOnBlock(t.Context())

		// then:
		require.NoError(t, err)
		assert.True(t, f.blockMarkedChecked())
		assert.Nil(t, f.storedPassCursor(t))
	})

	t.Run("a run stopped by the cap stores where it stopped and leaves the block unchecked", func(t *testing.T) {
		// given:
		f := newSyncFixture(t)
		f.givenMaxTxsPerRun(5)
		f.givenEndlessCandidates()

		// when:
		_, err := f.runOnBlock(t.Context())

		// then:
		require.NoError(t, err)
		assert.False(t, f.blockMarkedChecked())
		assert.Equal(t, syncCandidateAt("tx4", 4).CursorOf(), f.storedPassCursor(t))
	})

	t.Run("an open pass continues even on a block already checked", func(t *testing.T) {
		// given: the block was checked, and a later pass stopped at the cap
		f := newSyncFixture(t)
		f.givenCandidates("a")
		f.givenBlockAlreadyChecked(t)
		cursor := syncCandidateAt("tx4", 4).CursorOf()
		f.givenPassInProgress(t, cursor)

		// when:
		_, err := f.runOnBlock(t.Context())

		// then: the run was not skipped and started from the cursor
		require.NoError(t, err)
		require.NotEmpty(t, f.knownTx.findAfters)
		assert.Equal(t, cursor, f.knownTx.findAfters[0])

		// and: having reached the end, it closed the pass
		assert.Nil(t, f.storedPassCursor(t))
	})

	t.Run("without an open pass a checked block is skipped", func(t *testing.T) {
		// given:
		f := newSyncFixture(t)
		f.givenCandidates("a")
		f.givenBlockAlreadyChecked(t)

		// when:
		_, err := f.runOnBlock(t.Context())

		// then:
		require.NoError(t, err)
		assert.Zero(t, f.knownTx.findCalls)
	})

	t.Run("a failed run keeps the pass where it was", func(t *testing.T) {
		// given: an open pass and a run that fails
		f := newSyncFixture(t)
		cursor := syncCandidateAt("tx4", 4).CursorOf()
		f.givenPassInProgress(t, cursor)
		f.knownTx.findErr = errSyncBoom

		// when:
		_, err := f.runOnBlock(t.Context())

		// then:
		require.ErrorIs(t, err, errSyncBoom)
		assert.Equal(t, cursor, f.storedPassCursor(t))
		assert.False(t, f.blockMarkedChecked())
	})
}

// Each tx is looked at once per pass, never more than once per block: a pass longer than the
// cap does not revisit the oldest txs every minute (no head-of-line starvation, and failed
// attempts keep counting per block, not per run).
func TestSynchronizeTxStatusesInternal_APassVisitsEachTxOnce(t *testing.T) {
	// given: a backlog of 8 with a cap of 3; the repo follows the cursor like the database
	f := newSyncFixture(t)
	f.givenMaxTxsPerRun(3)
	backlog := syncCandidatePage(0, 8)
	f.knownTx.candidatePages = nil
	f.knownTx.candidatePagesAfter = func(after *entity.KnownTxSyncCursor) []*entity.KnownTxForStatusSync {
		for i, tx := range backlog {
			if after == nil {
				return backlog
			}
			if tx.TxID == after.TxID {
				return backlog[i+1:]
			}
		}
		return nil
	}

	// when: runs follow each other on the same block until the pass closes
	for range 3 {
		_, err := f.runOnBlock(t.Context())
		require.NoError(t, err)
	}

	// then: the three runs took the backlog in order, each tx once
	require.Len(t, f.services.statusCalls, 3)
	assert.Equal(t, []string{"tx0", "tx1", "tx2"}, f.services.statusCalls[0])
	assert.Equal(t, []string{"tx3", "tx4", "tx5"}, f.services.statusCalls[1])
	assert.Equal(t, []string{"tx6", "tx7"}, f.services.statusCalls[2])

	// and: the pass is closed and the block marked, so the next run waits for the next block
	assert.Nil(t, f.storedPassCursor(t))
	assert.True(t, f.blockMarkedChecked())
	_, err := f.runOnBlock(t.Context())
	require.NoError(t, err)
	assert.Len(t, f.services.statusCalls, 3)
}

func TestDoSynchronizeTxStatuses_ErrorsBeforeAnyTxIsProvenReturnNothing(t *testing.T) {
	tests := map[string]struct {
		arrange func(f *syncFixture)
		message string
	}{
		"reading the last no-send check fails": {
			arrange: func(f *syncFixture) { f.kv.getErr = errSyncBoom },
			message: "failed to get statuses ready to sync",
		},
		"finding the candidates fails": {
			arrange: func(f *syncFixture) { f.knownTx.findErr = errSyncBoom },
			message: "FindKnownTxIDsReadyForStatusSync failed",
		},
		"looking up the references fails": {
			arrange: func(f *syncFixture) { f.txRepo.referencesErr = errSyncBoom },
			message: "failed to find references for txIDs",
		},
		"looking up the labels fails": {
			arrange: func(f *syncFixture) { f.txRepo.labelsErr = errSyncBoom },
			message: "failed to find labels for txIDs",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// given:
			f := newSyncFixture(t)
			f.givenCandidates("a")
			f.givenMined("a", 850_001)
			test.arrange(f)

			// when:
			statuses, err := f.run(t.Context())

			// then:
			require.ErrorIs(t, err, errSyncBoom)
			require.ErrorContains(t, err, test.message)
			assert.Nil(t, statuses)
			assert.Empty(t, f.knownTx.mined)
		})
	}
}

// Every status returned here is already committed as mined and a completed tx is never selected
// again, so dropping one would lose its event for good.
func TestDoSynchronizeTxStatuses_ErrorsAfterProvingKeepTheProvenStatuses(t *testing.T) {
	tests := map[string]struct {
		arrange     func(f *syncFixture)
		message     string
		wantTxIDs   []string
		wantMined   int
		wantBumped  bool
		wantTimeout bool
	}{
		"finding the transaction rows of the second tx fails": {
			arrange:   func(f *syncFixture) { f.txRepo.idsErrFor["b"] = errSyncBoom },
			message:   "failed to find transaction IDs by txID b",
			wantTxIDs: []string{"a"},
			wantMined: 1,
		},
		"storing the proof of the second tx fails": {
			arrange:   func(f *syncFixture) { f.knownTx.minedErrFor["b"] = errSyncBoom },
			message:   "failed to update proven txs as mined",
			wantTxIDs: []string{"a"},
			wantMined: 1,
		},
		"counting the failed attempts fails": {
			arrange:    func(f *syncFixture) { f.knownTx.attemptsErr = errSyncBoom },
			message:    "failed to increase attempts for txs",
			wantTxIDs:  []string{"a", "b"},
			wantMined:  2,
			wantBumped: true,
		},
		"applying the proof timeouts fails": {
			arrange:     func(f *syncFixture) { f.knownTx.timeoutErr = errSyncBoom },
			message:     "failed to apply proof timeouts for txs above attempts",
			wantTxIDs:   []string{"a", "b"},
			wantMined:   2,
			wantBumped:  true,
			wantTimeout: true,
		},
		"the final review fails": {
			arrange: func(f *syncFixture) {
				f.knownTx.timeoutResult = []models.KnownTx{{TxID: "c", Status: wdk.ProvenTxStatusUnsent}}
				f.knownTx.reviewErr = errSyncBoom
			},
			message:     "failed to review known tx statuses",
			wantTxIDs:   []string{"a", "b", "c"},
			wantMined:   2,
			wantBumped:  true,
			wantTimeout: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// given:
			f := newSyncFixture(t)
			f.givenCandidates("a", "b")
			f.givenMined("a", 850_001)
			f.givenMined("b", 850_002)
			test.arrange(f)

			// when:
			statuses, err := f.run(t.Context())

			// then:
			require.ErrorIs(t, err, errSyncBoom)
			require.ErrorContains(t, err, test.message)
			assert.Equal(t, test.wantTxIDs, syncTxIDs(statuses))
			assert.Len(t, f.knownTx.mined, test.wantMined)
			assert.Equal(t, test.wantBumped, len(f.knownTx.attemptBumps) > 0)
			assert.Equal(t, test.wantTimeout, len(f.knownTx.timeoutArgs) > 0)
		})
	}
}

func TestDoSynchronizeTxStatuses_StopsWhenContextIsCanceled(t *testing.T) {
	// given: three provable txs and a context that is canceled while the first proof is fetched
	f := newSyncFixture(t)
	f.givenCandidates("a", "b", "c")
	f.givenMined("a", 850_001)
	f.givenMined("b", 850_002)
	f.givenMined("c", 850_003)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.services.onMerklePath = func(txID string) {
		if txID == "a" {
			cancel()
		}
	}

	// when:
	statuses, err := f.run(ctx)

	// then: the tx being proven when the cancel hit is finished, the rest is not started
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "context canceled, aborting synchronizeTxStatuses")
	assert.Equal(t, []string{"a"}, syncTxIDs(statuses))
	assert.NotContains(t, f.rec.snapshot(), "merkle:b")

	// and: nothing after the loop runs
	assert.Empty(t, f.knownTx.attemptBumps)
	assert.Empty(t, f.knownTx.timeoutArgs)
	assert.Equal(t, 0, f.knownTx.reviewCalls)
}

func TestGetStatusesReadyToSync(t *testing.T) {
	t.Run("includes no-send when it was never checked and records the check", func(t *testing.T) {
		// given:
		f := newSyncFixture(t)
		delete(f.kv.data, noSendLastCheck)

		// when:
		statuses, err := f.sync.getStatusesReadyToSync(t.Context())

		// then:
		require.NoError(t, err)
		assert.Equal(t, append(append([]wdk.ProvenTxReqStatus{}, statusesReadyToSync...), wdk.ProvenTxStatusNoSend), statuses)
		assert.Contains(t, f.kv.data, noSendLastCheck)
	})

	t.Run("includes no-send once the check period has passed", func(t *testing.T) {
		// given:
		f := newSyncFixture(t)
		f.kv.data[noSendLastCheck] = []byte(time.Now().Add(-25 * time.Hour).Format(time.RFC3339))

		// when:
		statuses, err := f.sync.getStatusesReadyToSync(t.Context())

		// then:
		require.NoError(t, err)
		assert.Contains(t, statuses, wdk.ProvenTxStatusNoSend)
	})

	t.Run("leaves no-send out inside the check period", func(t *testing.T) {
		// given:
		f := newSyncFixture(t)

		// when:
		statuses, err := f.sync.getStatusesReadyToSync(t.Context())

		// then:
		require.NoError(t, err)
		assert.Equal(t, statusesReadyToSync, statuses)
	})

	t.Run("leaves no-send out and resets the check when the stored time is unreadable", func(t *testing.T) {
		// given:
		f := newSyncFixture(t)
		f.kv.data[noSendLastCheck] = []byte("not a time")

		// when:
		statuses, err := f.sync.getStatusesReadyToSync(t.Context())

		// then:
		require.NoError(t, err)
		assert.Equal(t, statusesReadyToSync, statuses)
		_, parseErr := time.Parse(time.RFC3339, string(f.kv.data[noSendLastCheck]))
		assert.NoError(t, parseErr)
	})
}

func TestReviewKnownTxStatuses(t *testing.T) {
	failedTxs := func(txIDs ...string) []*entity.KnownTxForStatusSync {
		txs := make([]*entity.KnownTxForStatusSync, 0, len(txIDs))
		for _, txID := range txIDs {
			txs = append(txs, &entity.KnownTxForStatusSync{TxID: txID, Status: wdk.ProvenTxStatusInvalid})
		}
		return txs
	}

	t.Run("fails the transactions of terminally failed txs and loses their inputs", func(t *testing.T) {
		// given: one failed tx with two transaction rows and one with a single row
		f := newSyncFixture(t)
		f.txRepo.ids["a"] = []uint{1, 2}
		f.txRepo.ids["b"] = []uint{3}
		f.knownTx.reviewPages = func(call int) []*entity.KnownTxForStatusSync {
			if call == 0 {
				return failedTxs("a", "b")
			}
			return nil
		}

		// when:
		err := f.sync.reviewKnownTxStatuses(t.Context())

		// then: every transaction row is failed and the outputs it created are not spendable
		require.NoError(t, err)
		assert.Equal(t, []uint{1, 2, 3}, f.txRepo.failedTransactionIDs)
		assert.Equal(t, []uint{1, 2, 3}, f.outputs.notSpendable)

		// and: the inputs it spent are NOT restored: the verdict can be a false positive
		assert.Empty(t, f.outputs.restored)
	})

	t.Run("asks for the terminal failure statuses a page at a time", func(t *testing.T) {
		// given:
		f := newSyncFixture(t)

		// when:
		err := f.sync.reviewKnownTxStatuses(t.Context())

		// then:
		require.NoError(t, err)
		assert.Equal(t, [][]wdk.ProvenTxReqStatus{{wdk.ProvenTxStatusInvalid, wdk.ProvenTxStatusDoubleSpend}}, f.knownTx.reviewStatus)
		assert.Equal(t, []int{reviewKnownTxStatusesPerPage}, f.knownTx.reviewLimits)
	})

	t.Run("reads the next page only after a full one", func(t *testing.T) {
		// given: a full page followed by a short one
		f := newSyncFixture(t)
		f.knownTx.reviewPages = func(call int) []*entity.KnownTxForStatusSync {
			size := reviewKnownTxStatusesPerPage
			if call > 0 {
				size = 1
			}
			txs := make([]*entity.KnownTxForStatusSync, 0, size)
			for i := range size {
				txs = append(txs, &entity.KnownTxForStatusSync{TxID: fmt.Sprintf("tx-%d-%d", call, i)})
			}
			return txs
		}

		// when:
		err := f.sync.reviewKnownTxStatuses(t.Context())

		// then:
		require.NoError(t, err)
		assert.Equal(t, 2, f.knownTx.reviewCalls)
	})

	t.Run("stops after the maximum number of pages", func(t *testing.T) {
		// given: the repo never runs out of full pages
		f := newSyncFixture(t)
		f.knownTx.reviewPages = func(call int) []*entity.KnownTxForStatusSync {
			txs := make([]*entity.KnownTxForStatusSync, 0, reviewKnownTxStatusesPerPage)
			for i := range reviewKnownTxStatusesPerPage {
				txs = append(txs, &entity.KnownTxForStatusSync{TxID: fmt.Sprintf("tx-%d-%d", call, i)})
			}
			return txs
		}

		// when:
		err := f.sync.reviewKnownTxStatuses(t.Context())

		// then:
		require.NoError(t, err)
		assert.Equal(t, reviewKnownTxStatusesMaxPages, f.knownTx.reviewCalls)
	})

	t.Run("returns the error of the step that fails", func(t *testing.T) {
		tests := map[string]struct {
			arrange func(f *syncFixture)
			message string
		}{
			"finding the failed txs": {
				arrange: func(f *syncFixture) { f.knownTx.reviewErr = errSyncBoom },
				message: "failed to find terminal failed known txs needing review",
			},
			"finding the transaction rows": {
				arrange: func(f *syncFixture) { f.txRepo.idsErrFor["a"] = errSyncBoom },
				message: "failed to find transaction IDs for terminal failed tx a",
			},
			"failing the transaction": {
				arrange: func(f *syncFixture) { f.txRepo.statusUpdateErr = errSyncBoom },
				message: "failed to set failed transaction status for tx a",
			},
			"marking the created outputs": {
				arrange: func(f *syncFixture) { f.outputs.markErr = errSyncBoom },
				message: "failed to mark created outputs as not spendable for terminal failed tx a",
			},
			"running the unit of work": {
				arrange: func(f *syncFixture) { f.uow.err = errSyncBoom },
				message: "boom",
			},
		}
		for name, test := range tests {
			t.Run(name, func(t *testing.T) {
				// given:
				f := newSyncFixture(t)
				f.txRepo.ids["a"] = []uint{1}
				f.knownTx.reviewPages = func(int) []*entity.KnownTxForStatusSync { return failedTxs("a") }
				test.arrange(f)

				// when:
				err := f.sync.reviewKnownTxStatuses(t.Context())

				// then:
				require.ErrorIs(t, err, errSyncBoom)
				require.ErrorContains(t, err, test.message)
			})
		}
	})
}
