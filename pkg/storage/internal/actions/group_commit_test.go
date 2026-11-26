package actions

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/actionstore"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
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
