package services

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/arcade"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// newTestGate is a gate on the given clock, without jitter, whose sleep must be set by the test.
func newTestGate(now func() time.Time) *broadcastGate {
	g := newBroadcastGate(defaultMaxBackpressureWait)
	g.now = now
	g.jitter = func(d time.Duration) time.Duration { return d }
	return g
}

type gateFixture struct {
	gate   *broadcastGate
	clock  time.Time
	sleeps []time.Duration
}

func newGateFixture() *gateFixture {
	f := &gateFixture{clock: time.Now()}
	f.gate = newTestGate(func() time.Time { return f.clock })
	f.gate.sleep = func(_ context.Context, d time.Duration) {
		f.sleeps = append(f.sleeps, d)
		f.clock = f.clock.Add(d)
	}
	return f
}

func (f *gateFixture) farFuture() time.Time { return f.clock.Add(time.Hour) }

func rateLimited(retryAfter time.Duration) error {
	return &arcade.BackpressureError{RetryAfter: retryAfter, StatusCode: http.StatusTooManyRequests}
}

func TestBroadcastGate(t *testing.T) {
	t.Run("an open gate lets posts through without taking turns", func(t *testing.T) {
		given := newGateFixture()

		turn, err := given.gate.enter(t.Context(), given.farFuture())

		require.NoError(t, err)
		assert.False(t, turn)
		assert.Empty(t, given.sleeps)
	})

	t.Run("a pause holds every post back and the first one after it takes a turn", func(t *testing.T) {
		// given: some worker got a 429 asking for 5s
		given := newGateFixture()
		given.gate.leave(false, rateLimited(5*time.Second))

		// when: another worker wants to post
		turn, err := given.gate.enter(t.Context(), given.farFuture())

		// then:
		require.NoError(t, err)
		assert.True(t, turn)
		assert.Equal(t, []time.Duration{5 * time.Second}, given.sleeps)
	})

	t.Run("after a pause posts go out one at a time", func(t *testing.T) {
		// given: the first post after a pause is in flight
		given := newGateFixture()
		given.gate.leave(false, rateLimited(0))
		turn, err := given.gate.enter(t.Context(), given.farFuture())
		require.NoError(t, err)
		require.True(t, turn)

		// when: another worker wants to post
		entered := make(chan bool)
		go func() {
			otherTurn, _ := given.gate.enter(context.Background(), given.farFuture())
			entered <- otherTurn
		}()

		// then: it is held until that one is answered, and then takes the next turn
		select {
		case <-entered:
			require.Fail(t, "two posts were in flight while recovering")
		case <-time.After(50 * time.Millisecond):
		}
		given.gate.leave(true, nil)
		select {
		case otherTurn := <-entered:
			assert.True(t, otherTurn)
		case <-time.After(time.Second):
			require.Fail(t, "the post stayed held after its turn came")
		}
	})

	t.Run("the gate opens fully only after a streak of accepted posts", func(t *testing.T) {
		// given: a pause, and a streak cut short by another 429
		given := newGateFixture()
		given.gate.leave(false, rateLimited(0))
		take := func(answer error) {
			t.Helper()
			turn, err := given.gate.enter(t.Context(), given.farFuture())
			require.NoError(t, err)
			require.True(t, turn)
			given.gate.leave(turn, answer)
		}
		for range recoveryStreak - 1 {
			take(nil)
		}
		take(rateLimited(0))

		// when: a whole streak is accepted
		for range recoveryStreak {
			take(nil)
		}

		// then:
		turn, err := given.gate.enter(t.Context(), given.farFuture())
		require.NoError(t, err)
		assert.False(t, turn)
	})

	t.Run("gives up waiting for a turn when the budget runs out", func(t *testing.T) {
		given := newGateFixture()
		given.gate.leave(false, rateLimited(0))
		_, err := given.gate.enter(t.Context(), given.farFuture())
		require.NoError(t, err)

		_, err = given.gate.enter(t.Context(), given.clock.Add(20*time.Millisecond))

		require.ErrorIs(t, err, wdk.ErrBroadcastRateLimited)
	})

	t.Run("a rejected turn doubles the pause, an accepted one resets it", func(t *testing.T) {
		given := newGateFixture()

		given.gate.leave(false, rateLimited(0))
		turn, _ := given.gate.enter(t.Context(), given.farFuture())
		given.gate.leave(turn, rateLimited(0))
		turn, _ = given.gate.enter(t.Context(), given.farFuture())
		given.gate.leave(turn, nil)
		turn, _ = given.gate.enter(t.Context(), given.farFuture())
		given.gate.leave(turn, rateLimited(0))
		_, _ = given.gate.enter(t.Context(), given.farFuture())

		assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, time.Second}, given.sleeps)
	})

	t.Run("answers to posts sent before the pause do not stack strikes", func(t *testing.T) {
		// given: three workers posted at once and all got a 429
		given := newGateFixture()
		for range 3 {
			given.gate.leave(false, rateLimited(0))
		}

		// when:
		_, _ = given.gate.enter(t.Context(), given.farFuture())

		// then: one pause of the base step, not 4s
		assert.Equal(t, []time.Duration{time.Second}, given.sleeps)
	})

	t.Run("a pause is capped", func(t *testing.T) {
		given := newGateFixture()
		given.gate.leave(false, rateLimited(10*time.Minute))

		_, _ = given.gate.enter(t.Context(), given.farFuture())

		assert.Equal(t, []time.Duration{defaultMaxBackpressureWait}, given.sleeps)
	})

	t.Run("gives up at once when the pause outlasts the caller's budget", func(t *testing.T) {
		// given: Arcade is overloaded for 10s
		given := newGateFixture()
		given.gate.leave(false, &arcade.BackpressureError{RetryAfter: 10 * time.Second, StatusCode: http.StatusServiceUnavailable})

		// when: the caller allows 3s
		_, err := given.gate.enter(t.Context(), given.clock.Add(3*time.Second))

		// then: the status that closed the gate is reported, without waiting
		var backpressure *arcade.BackpressureError
		require.ErrorAs(t, err, &backpressure)
		assert.Equal(t, http.StatusServiceUnavailable, backpressure.StatusCode)
		assert.Equal(t, 10*time.Second, backpressure.RetryAfter)
		assert.Empty(t, given.sleeps)
	})

	t.Run("a turn that got no answer is passed on", func(t *testing.T) {
		given := newGateFixture()
		given.gate.leave(false, rateLimited(0))
		turn, _ := given.gate.enter(t.Context(), given.farFuture())
		require.True(t, turn)

		given.gate.leave(turn, context.Canceled)
		turn, err := given.gate.enter(t.Context(), given.farFuture())

		require.NoError(t, err)
		assert.True(t, turn)
	})

	t.Run("a post that panicked does not hold the others forever", func(t *testing.T) {
		// given: a pause, and a router whose primary panics on the first post after it
		given := newRouterFixture(t, 1)
		given.primary.responses = []func() (*wdk.PostedTxID, error){
			func() (*wdk.PostedTxID, error) { panic("boom") },
			successResponse(),
		}
		given.router.gate.leave(false, rateLimited(0))
		require.Panics(t, func() { given.broadcast() })

		// when:
		results := given.broadcast()

		// then: the next broadcast is not stuck behind the dead one
		require.Len(t, results, 1)
		require.NoError(t, results[0].Error)
	})
}
