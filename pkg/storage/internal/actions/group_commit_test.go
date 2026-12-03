package actions

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/actionstore"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/dbretry"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/groupcommit"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/repo"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/dbfixtures"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/randomizer"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// TestRunFunding_GroupedContentionIsRetriedOutsideTheSharedTransaction drives the funding retry
// loop through a real group committer: a contention attempt and a stale-index attempt fail on
// their own, the retry (with its backoff) happens outside any transaction, and only the third
// attempt's action is saved.
func TestRunFunding_GroupedContentionIsRetriedOutsideTheSharedTransaction(t *testing.T) {
	withShrunkFundingBackoff(t)

	db, cleanup := dbfixtures.TestDatabase(t)
	defer cleanup()

	logger := logging.NewTestLogger(t)
	committer := groupcommit.New(db.DB, logger, defs.GroupCommit{Enabled: true}, NewGroupScope)
	defer func() { require.NoError(t, committer.Close(context.Background())) }()

	c := &create{writer: actionstore.SQL{Repos: db.CreateRepositories()}, logger: logger, group: committer}

	calls := 0
	build := func(actionstore.Fund) (*entity.NewTx, error) {
		calls++
		switch calls {
		case 1:
			return nil, fmt.Errorf("reserving selected utxos: %w", wdk.ErrUTXOContention)
		case 2:
			return nil, &repo.StaleUTXOIndexError{OutputIDs: []uint{7}}
		default:
			return &entity.NewTx{UserID: 1, Status: wdk.TxStatusUnsigned, Reference: fmt.Sprintf("attempt-%d", calls)}, nil
		}
	}

	err := retryOnContention(t.Context(), logger, randomizer.NewTestRandomizer(), func() error {
		return c.runFunding(t.Context(), build)
	})

	require.NoError(t, err)
	assert.Equal(t, 3, calls)

	var refs []string
	require.NoError(t, db.DB.Model(&models.Transaction{}).Where("reference LIKE ?", "attempt-%").Pluck("reference", &refs).Error)
	assert.Equal(t, []string{"attempt-3"}, refs)

	batches, units := committer.Stats()
	assert.Equal(t, uint64(3), batches, "every attempt is a unit of its own; the backoff runs between batches")
	assert.Equal(t, uint64(3), units)
}

type countingWriter struct{ calls int }

func (w *countingWriter) FundAndSave(context.Context, actionstore.Build) error {
	w.calls++
	return nil
}

// TestRunFunding_UsesTheWriterWhenNotGrouped pins the ungrouped paths: group commit off, and a
// writer other than the SQL one (group commit shares SQL transactions only).
func TestRunFunding_UsesTheWriterWhenNotGrouped(t *testing.T) {
	db, cleanup := dbfixtures.TestDatabase(t)
	defer cleanup()

	logger := logging.NewTestLogger(t)
	committer := groupcommit.New(db.DB, logger, defs.GroupCommit{Enabled: true}, NewGroupScope)
	defer func() { require.NoError(t, committer.Close(context.Background())) }()

	for name, group := range map[string]GroupCommitter{"group commit off": nil, "non-SQL writer": committer} {
		t.Run(name, func(t *testing.T) {
			w := &countingWriter{}
			c := &create{writer: w, logger: logger, group: group}

			require.NoError(t, c.runFunding(t.Context(), nil))
			assert.Equal(t, 1, w.calls)
		})
	}

	batches, _ := committer.Stats()
	assert.Zero(t, batches)
}

// claimWithFailingBump runs the grouped claim of one claimable known tx while every attempts bump
// fails with the error bumpErr returns (nil lets the bump through).
func claimWithFailingBump(t *testing.T, bumpErr func() error) broadcastClaim {
	t.Helper()
	db, cleanup := dbfixtures.TestDatabase(t)
	t.Cleanup(cleanup)

	const txID = "aa00000000000000000000000000000000000000000000000000000000000000"
	require.NoError(t, db.DB.Create(&models.KnownTx{TxID: txID, Status: wdk.ProvenTxStatusUnsent}).Error)
	require.NoError(t, db.DB.Callback().Update().Before("gorm:update").Register("fail_attempts_bump", func(d *gorm.DB) {
		if m, ok := d.Statement.Dest.(map[string]any); ok {
			if _, bump := m["attempts"]; bump {
				if err := bumpErr(); err != nil {
					_ = d.AddError(err)
				}
			}
		}
	}))

	logger := logging.NewTestLogger(t)
	committer := groupcommit.New(db.DB, logger, defs.GroupCommit{Enabled: true}, NewGroupScope)
	t.Cleanup(func() { require.NoError(t, committer.Close(context.Background())) })

	repos := repo.NewSQLRepositories(db.DB, dbretry.NoRetry())
	p := &process{logger: logger, knownTxRepo: repos.KnownTx, group: committer}

	claim, claimed, err := p.claimKnownTxs(t.Context(), []string{txID})
	require.NoError(t, err)
	require.Equal(t, []string{txID}, claimed)

	var row models.KnownTx
	require.NoError(t, db.DB.First(&row, "tx_id = ?", txID).Error)
	assert.Equal(t, wdk.ProvenTxStatusSending, row.Status, "the claim committed")
	assert.Zero(t, row.Attempts, "the failed bump was rolled back")

	return claim
}

// A non-retryable bump failure leaves the claim committed and is reported to postClaimed.
func TestClaimKnownTxs_GroupedBumpFailureKeepsTheClaim(t *testing.T) {
	errBump := errors.New("bump failed")
	claim := claimWithFailingBump(t, func() error { return errBump })

	assert.True(t, claim.attemptsCounted)
	require.ErrorIs(t, claim.attemptsErr, errBump)
}

// A retryable bump failure fails the unit, so the claim runs solo and postClaimed bumps the
// attempts itself, with its retrying repository.
func TestClaimKnownTxs_GroupedRetryableBumpFailureRunsSolo(t *testing.T) {
	claim := claimWithFailingBump(t, func() error {
		return &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}
	})

	assert.False(t, claim.attemptsCounted)
	assert.NoError(t, claim.attemptsErr)
}
