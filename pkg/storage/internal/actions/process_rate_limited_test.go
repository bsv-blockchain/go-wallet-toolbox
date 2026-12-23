package actions

import (
	"context"
	"fmt"
	"testing"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/queryopts"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func rateLimitedServiceResult() *wdk.PostFromBEEFServiceResult {
	return &wdk.PostFromBEEFServiceResult{Name: "Arcade", Error: fmt.Errorf("post: %w", wdk.ErrBroadcastRateLimited)}
}

func TestBackgroundBroadcast_RateLimitedTxIsNotCountedAsPosted(t *testing.T) {
	// given: Arcade took the parent and then hit the rate limit on the child
	parent := newBroadcastTx(1)
	child := newChildOf(parent, 2)
	ids := txIDsOf(parent, child)
	f := newBroadcastFixture(t, []*transaction.Transaction{parent, child}, broadcastFixtureOpts{})
	f.services.result = append(newSuccessPostResultForAll(ids[0]), rateLimitedServiceResult())

	// when:
	results, err := f.process.BackgroundBroadcast(t.Context(), f.knownTx.beef, ids)

	// then: only the parent has an outcome and an attempt
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.False(t, results[0].RateLimited())
	assert.True(t, results[1].RateLimited())
	assert.Equal(t, [][]string{{ids[0]}}, f.knownTx.attemptsCalls)
}

// sweepKnownTxRepo adds the page query of the send_waiting sweep to the broadcast fixture.
type sweepKnownTxRepo struct {
	*broadcastKnownTxRepo

	waiting []*entity.KnownTxForStatusSync
}

func (r *sweepKnownTxRepo) FindKnownTxIDsByStatuses(context.Context, []wdk.ProvenTxReqStatus, ...queryopts.Options) ([]*entity.KnownTxForStatusSync, error) {
	return r.waiting, nil
}

func TestSendWaitingTransactions_StopsAtTheRateLimit(t *testing.T) {
	// given: two waiting transactions and an Arcade over its rate limit
	a, b := newBroadcastTx(1), newBroadcastTx(2)
	ids := txIDsOf(a, b)
	f := newBroadcastFixture(t, []*transaction.Transaction{a, b}, broadcastFixtureOpts{scripts: stubScriptsVerifier{ok: true}})
	f.services.result = wdk.PostFromBeefResult{rateLimitedServiceResult()}
	f.process.knownTxRepo = &sweepKnownTxRepo{
		broadcastKnownTxRepo: f.knownTx,
		waiting:              []*entity.KnownTxForStatusSync{waitingTx(ids[0], nil), waitingTx(ids[1], nil)},
	}

	// when:
	result, err := f.process.SendWaitingTransactions(t.Context(), 0)

	// then: the second one is left for the next run, and no outcome is published
	require.NoError(t, err)
	assert.Equal(t, 1, f.rec.count("post"))
	assert.Empty(t, result.NotDelayedResults)
}
