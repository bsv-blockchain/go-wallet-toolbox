package repo_test

import (
	"strings"
	"testing"
	"time"

	"github.com/go-softwarelab/common/pkg/to"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/dbretry"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/repo"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/dbfixtures"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// broadcast_at starts the proof wait. It is set when the wallet first claims a tx for a
// post, kept by later status writes, cleared by a requeue for rebroadcast (the next claim
// sets it again) and reset by a reorg.

func TestBroadcastAtLifecycle(t *testing.T) {
	// given: a tx waiting to be posted.
	db, cleanup := dbfixtures.TestDatabase(t)
	defer cleanup()

	repos := repo.NewSQLRepositories(db.DB, dbretry.NoRetry())
	ctx := t.Context()

	txID := "4444444444444444444444444444444444444444444444444444444444444444"
	require.NoError(t, db.DB.Create(&models.KnownTx{TxID: txID, Status: wdk.ProvenTxStatusUnsent}).Error)

	broadcastAt := func() *time.Time {
		var row models.KnownTx
		require.NoError(t, db.DB.First(&row, "tx_id = ?", txID).Error)
		return row.BroadcastAt
	}
	require.Nil(t, broadcastAt())

	// when: the tx is claimed for its first post.
	claimed, err := repos.ClaimKnownTxsForBroadcast(ctx, []string{txID})
	require.NoError(t, err)
	require.Equal(t, []string{txID}, claimed)

	// then: the proof wait starts now.
	first := broadcastAt()
	require.NotNil(t, first)
	assert.WithinDuration(t, time.Now(), *first, time.Minute)

	// when: the post is accepted later.
	time.Sleep(10 * time.Millisecond)
	require.NoError(t, repos.UpdateKnownTxStatus(ctx, txID, wdk.ProvenTxStatusUnmined, nil, nil))

	// then: the first value is kept.
	require.NotNil(t, broadcastAt())
	assert.True(t, first.Equal(*broadcastAt()), "a later broadcast-status write must keep the first broadcast_at")

	// when: the proof times out and the tx is requeued for a rebroadcast.
	require.NoError(t, repos.IncreaseKnownTxAttemptsForTxIDs(ctx, []string{txID}))
	updated, err := repos.ApplyProofTimeouts(ctx, 1, 0, []wdk.ProvenTxReqStatus{wdk.ProvenTxStatusUnmined})
	require.NoError(t, err)
	require.Len(t, updated, 1)
	require.Equal(t, wdk.ProvenTxStatusUnsent, updated[0].Status)

	// then: the wait is cleared...
	require.Nil(t, broadcastAt())

	// and: the next claim starts it again.
	_, err = repos.ClaimKnownTxsForBroadcast(ctx, []string{txID})
	require.NoError(t, err)
	require.NotNil(t, broadcastAt())
	assert.True(t, broadcastAt().After(*first), "the rebroadcast claim must restart the proof wait")
}

func TestBroadcastAtResetByReorg(t *testing.T) {
	// given: a mined tx broadcast a long time ago, and a received one this wallet never posted.
	db, cleanup := dbfixtures.TestDatabase(t)
	defer cleanup()

	repos := repo.NewSQLRepositories(db.DB, dbretry.NoRetry())

	txID := "5555555555555555555555555555555555555555555555555555555555555555"
	receivedTxID := "9999999999999999999999999999999999999999999999999999999999999999"
	const blockHash = "000000000000000000000000000000000000000000000000000000000000abcd"
	longAgo := time.Now().Add(-24 * time.Hour)
	require.NoError(t, db.DB.Create(&[]models.KnownTx{
		{TxID: txID, Status: wdk.ProvenTxStatusCompleted, BlockHash: to.Ptr(blockHash), BroadcastAt: &longAgo},
		{TxID: receivedTxID, Status: wdk.ProvenTxStatusCompleted, BlockHash: to.Ptr(blockHash)},
	}).Error)

	// when: its block is orphaned.
	_, err := repos.InvalidateMerkleProofsByBlockHash(t.Context(), []string{blockHash})
	require.NoError(t, err)

	// then: the proof wait restarts, so the SSE re-proof gets its window first.
	var row models.KnownTx
	require.NoError(t, db.DB.First(&row, "tx_id = ?", txID).Error)
	require.Equal(t, wdk.ProvenTxStatusReorg, row.Status)
	require.NotNil(t, row.BroadcastAt)
	assert.WithinDuration(t, time.Now(), *row.BroadcastAt, time.Minute)

	// and: the received tx stays overdue, since no SSE re-proof comes for it.
	var received models.KnownTx
	require.NoError(t, db.DB.First(&received, "tx_id = ?", receivedTxID).Error)
	require.Equal(t, wdk.ProvenTxStatusReorg, received.Status)
	assert.Nil(t, received.BroadcastAt)
}

func TestFindKnownTxIDsReadyForStatusSyncCutoff(t *testing.T) {
	// given: unmined txs posted before and after the cutoff, and one this wallet never posted.
	db, cleanup := dbfixtures.TestDatabase(t)
	defer cleanup()

	repos := repo.NewSQLRepositories(db.DB, dbretry.NoRetry())

	cutoff := time.Now().Add(-time.Hour)
	before := cutoff.Add(-time.Minute)
	after := cutoff.Add(time.Minute)

	const (
		postedBefore = "6666666666666666666666666666666666666666666666666666666666666666"
		postedAfter  = "7777777777777777777777777777777777777777777777777777777777777777"
		neverPosted  = "8888888888888888888888888888888888888888888888888888888888888888"
	)
	require.NoError(t, db.DB.Create(&[]models.KnownTx{
		{TxID: postedBefore, Status: wdk.ProvenTxStatusUnmined, BroadcastAt: &before},
		{TxID: postedAfter, Status: wdk.ProvenTxStatusUnmined, BroadcastAt: &after},
		{TxID: neverPosted, Status: wdk.ProvenTxStatusUnmined},
	}).Error)

	// when:
	rows, err := repos.FindKnownTxIDsReadyForStatusSync(t.Context(), []wdk.ProvenTxReqStatus{wdk.ProvenTxStatusUnmined}, 0, &cutoff, nil, 0)
	require.NoError(t, err)

	// then: the tx posted after the cutoff still waits; the others are overdue.
	txIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		txIDs = append(txIDs, row.TxID)
	}
	assert.ElementsMatch(t, []string{postedBefore, neverPosted}, txIDs)
}

func TestFindKnownTxIDsReadyForStatusSyncKeyset(t *testing.T) {
	// given: unmined txs, two of them created at the same instant
	db, cleanup := dbfixtures.TestDatabase(t)
	defer cleanup()

	repos := repo.NewSQLRepositories(db.DB, dbretry.NoRetry())

	t0 := time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond)
	t1 := t0.Add(time.Minute)
	t2 := t1.Add(time.Minute)

	const (
		oldest  = "1111111111111111111111111111111111111111111111111111111111111111"
		tiedLow = "2222222222222222222222222222222222222222222222222222222222222222"
		tiedHi  = "3333333333333333333333333333333333333333333333333333333333333333"
		newest  = "4444444444444444444444444444444444444444444444444444444444444444"
	)
	require.NoError(t, db.DB.Create(&[]models.KnownTx{
		{TxID: newest, Status: wdk.ProvenTxStatusUnmined, CreatedAt: t2},
		{TxID: tiedHi, Status: wdk.ProvenTxStatusUnmined, CreatedAt: t1},
		{TxID: oldest, Status: wdk.ProvenTxStatusUnmined, CreatedAt: t0},
		{TxID: tiedLow, Status: wdk.ProvenTxStatusUnmined, CreatedAt: t1},
	}).Error)
	statuses := []wdk.ProvenTxReqStatus{wdk.ProvenTxStatusUnmined}

	txIDsOf := func(rows []*entity.KnownTxForStatusSync) []string {
		txIDs := make([]string, 0, len(rows))
		for _, row := range rows {
			txIDs = append(txIDs, row.TxID)
		}
		return txIDs
	}

	t.Run("from the start: oldest first, tx_id breaks ties, the limit applies", func(t *testing.T) {
		// when:
		rows, err := repos.FindKnownTxIDsReadyForStatusSync(t.Context(), statuses, 0, nil, nil, 3)

		// then:
		require.NoError(t, err)
		assert.Equal(t, []string{oldest, tiedLow, tiedHi}, txIDsOf(rows))

		// and: each row carries the position the next page continues from
		require.Len(t, rows, 3)
		assert.WithinDuration(t, t1, rows[2].CreatedAt, time.Millisecond)
	})

	t.Run("after a cursor: only the rows past it, including the other half of a tie", func(t *testing.T) {
		// given: a cursor on the lower tx of the tie
		first, err := repos.FindKnownTxIDsReadyForStatusSync(t.Context(), statuses, 0, nil, nil, 2)
		require.NoError(t, err)
		require.Equal(t, []string{oldest, tiedLow}, txIDsOf(first))
		cursor := &entity.KnownTxSyncCursor{CreatedAt: first[1].CreatedAt, TxID: first[1].TxID}

		// when:
		rows, err := repos.FindKnownTxIDsReadyForStatusSync(t.Context(), statuses, 0, nil, cursor, 10)

		// then:
		require.NoError(t, err)
		assert.Equal(t, []string{tiedHi, newest}, txIDsOf(rows))
	})
}

func TestFindKnownTxIDsReadyForStatusSyncMergesStatuses(t *testing.T) {
	// given: due txs in several statuses with interleaved ages, and two that are not due
	db, cleanup := dbfixtures.TestDatabase(t)
	defer cleanup()

	repos := repo.NewSQLRepositories(db.DB, dbretry.NoRetry())

	t0 := time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond)
	require.NoError(t, db.DB.Create(&[]models.KnownTx{
		{TxID: "c", Status: wdk.ProvenTxStatusUnmined, CreatedAt: t0.Add(2 * time.Minute)},
		{TxID: "a", Status: wdk.ProvenTxStatusUnmined, CreatedAt: t0},
		{TxID: "b", Status: wdk.ProvenTxStatusCallback, CreatedAt: t0.Add(time.Minute)},
		{TxID: "d", Status: wdk.ProvenTxStatusUnsent, WasBroadcast: true, CreatedAt: t0.Add(2 * time.Minute)},
		{TxID: "e", Status: wdk.ProvenTxStatusCallback, CreatedAt: t0.Add(3 * time.Minute)},
		{TxID: "never-broadcast", Status: wdk.ProvenTxStatusUnsent, CreatedAt: t0},
		{TxID: "done", Status: wdk.ProvenTxStatusCompleted, CreatedAt: t0},
	}).Error)
	// A status given twice must not return its txs twice.
	statuses := []wdk.ProvenTxReqStatus{wdk.ProvenTxStatusUnmined, wdk.ProvenTxStatusCallback, wdk.ProvenTxStatusUnmined}

	// when: paging two at a time
	var pages [][]string
	var cursor *entity.KnownTxSyncCursor
	for {
		rows, err := repos.FindKnownTxIDsReadyForStatusSync(t.Context(), statuses, 0, nil, cursor, 2)
		require.NoError(t, err)
		if len(rows) == 0 {
			break
		}
		page := make([]string, 0, len(rows))
		for _, row := range rows {
			page = append(page, row.TxID)
		}
		pages = append(pages, page)
		require.LessOrEqual(t, len(pages), 3)
		cursor = rows[len(rows)-1].CursorOf()
	}

	// then: the pages follow one order across the statuses
	assert.Equal(t, [][]string{{"a", "b"}, {"c", "d"}, {"e"}}, pages)

	// and: without a limit everything due comes back in that order
	rows, err := repos.FindKnownTxIDsReadyForStatusSync(t.Context(), statuses, 0, nil, nil, 0)
	require.NoError(t, err)
	require.Len(t, rows, 5)
	assert.Equal(t, "e", rows[4].TxID)
}

func TestFindKnownTxIDsReadyForStatusSyncReadsTheIndexInOrder(t *testing.T) {
	// given:
	db, cleanup := dbfixtures.TestDatabase(t)
	defer cleanup()
	if db.DB.Name() != "sqlite" {
		t.Skip("reads the SQLite query plan; Postgres picks a sequential scan on a tiny table")
	}

	// and: the last query is captured (the subqueries are built through the same callback first)
	var sql string
	var vars []any
	require.NoError(t, db.DB.Callback().Query().After("gorm:query").Register("test:capture", func(tx *gorm.DB) {
		sql, vars = tx.Statement.SQL.String(), tx.Statement.Vars
	}))
	repos := repo.NewSQLRepositories(db.DB, dbretry.NoRetry())
	cutoff := time.Now()

	// when: a page past a cursor is read
	_, err := repos.FindKnownTxIDsReadyForStatusSync(t.Context(),
		[]wdk.ProvenTxReqStatus{wdk.ProvenTxStatusUnmined, wdk.ProvenTxStatusReorg}, time.Minute, &cutoff,
		&entity.KnownTxSyncCursor{CreatedAt: cutoff.Add(-time.Hour), TxID: "a"}, 10)
	require.NoError(t, err)
	require.NoError(t, db.DB.Callback().Query().Remove("test:capture"))

	var plan []struct{ Detail string }
	require.NoError(t, db.DB.Raw("EXPLAIN QUERY PLAN "+sql, vars...).Scan(&plan).Error)

	// then: each status is one index range starting at the cursor
	ranges := 0
	for _, step := range plan {
		if strings.Contains(step.Detail, "known_txes") {
			assert.Contains(t, step.Detail, "idx_known_txes_status_created_at_tx_id (status=? AND created_at>?)")
			ranges++
		}
	}
	assert.Equal(t, 3, ranges, "unmined, reorg and unsent: %+v", plan)
}
