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
	g := newBroadcastGate()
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
	t.Run("an open gate lets posts through at once", func(t *testing.T) {
		given := newGateFixture()

		for range 100 {
			pass, err := given.gate.enter(t.Context(), given.farFuture())
			require.NoError(t, err)
			given.gate.leave(pass, nil)
		}

		assert.Empty(t, given.sleeps)
	})

	t.Run("a pause holds every post back", func(t *testing.T) {
		// given: some worker got a 429 asking for 5s
		given := newGateFixture()
		given.gate.leave(gatePass{}, rateLimited(5*time.Second))

		// when: another worker wants to post
		_, err := given.gate.enter(t.Context(), given.farFuture())

		// then:
		require.NoError(t, err)
		assert.Equal(t, []time.Duration{5 * time.Second}, given.sleeps)
	})

	t.Run("after a pause posts are spaced, faster with every accepted one", func(t *testing.T) {
		given := newGateFixture()
		given.gate.leave(gatePass{}, rateLimited(0))

		for range 4 {
			pass, err := given.gate.enter(t.Context(), given.farFuture())
			require.NoError(t, err)
			given.gate.leave(pass, nil)
		}

		require.Len(t, given.sleeps, 4)
		for i := 2; i < 4; i++ {
			assert.Less(t, given.sleeps[i], given.sleeps[i-1])
		}
	})

	t.Run("a post that did not have to wait for its slot does not raise the rate", func(t *testing.T) {
		// given: a paced gate, and fewer broadcasts than it allows
		given := newGateFixture()
		given.gate.leave(gatePass{}, rateLimited(0))
		before := given.gate.rate

		// when:
		for range 5 {
			given.clock = given.clock.Add(time.Minute)
			pass, err := given.gate.enter(t.Context(), given.farFuture())
			require.NoError(t, err)
			given.gate.leave(pass, nil)
		}

		// then:
		assert.InDelta(t, before, given.gate.rate, 0)
	})

	t.Run("gives up waiting for its place in the line when the budget runs out", func(t *testing.T) {
		// given: another post is waiting for the next slot
		given := newGateFixture()
		given.gate.leave(gatePass{}, rateLimited(0))
		given.gate.front <- struct{}{}

		_, err := given.gate.enter(t.Context(), given.clock.Add(time.Second+20*time.Millisecond))

		require.ErrorIs(t, err, wdk.ErrBroadcastRateLimited)
	})

	t.Run("another 429 after the pause doubles the pause, an accepted post resets it", func(t *testing.T) {
		given := newGateFixture()
		answer := func(err error) {
			t.Helper()
			pass, enterErr := given.gate.enter(t.Context(), given.farFuture())
			require.NoError(t, enterErr)
			given.gate.leave(pass, err)
		}
		pause := func() time.Duration { return given.gate.notBefore.Sub(given.clock) }

		answer(rateLimited(0))
		assert.Equal(t, time.Second, pause())
		answer(rateLimited(0))
		assert.Equal(t, 2*time.Second, pause())
		answer(nil)
		answer(rateLimited(0))
		assert.Equal(t, time.Second, pause())
	})

	t.Run("429s in a row, with nothing accepted in between, lower the rate only once", func(t *testing.T) {
		// given: a gate that has learned a limit
		given := newGateFixture()
		given.gate.rate, given.gate.limit = 10, 10

		// when:
		for range 4 {
			pass, err := given.gate.enter(t.Context(), given.farFuture())
			require.NoError(t, err)
			given.gate.leave(pass, rateLimited(0))
		}

		// then:
		assert.InDelta(t, 10*rateBackoff, given.gate.rate, 1e-9)
	})

	t.Run("answers to posts sent before the pause do not stack strikes", func(t *testing.T) {
		// given: three workers posted at once and all got a 429
		given := newGateFixture()
		for range 3 {
			given.gate.leave(gatePass{}, rateLimited(0))
		}

		// when:
		_, _ = given.gate.enter(t.Context(), given.farFuture())

		// then: one pause of the base step, not 4s
		assert.Equal(t, []time.Duration{time.Second}, given.sleeps)
	})

	t.Run("a pause is capped", func(t *testing.T) {
		given := newGateFixture()
		given.gate.leave(gatePass{}, rateLimited(10*time.Minute))

		_, _ = given.gate.enter(t.Context(), given.farFuture())

		assert.Equal(t, []time.Duration{defaultMaxBackpressureWait}, given.sleeps)
	})

	t.Run("gives up at once when the pause outlasts the caller's budget", func(t *testing.T) {
		// given: Arcade is overloaded for 10s
		given := newGateFixture()
		given.gate.leave(gatePass{}, &arcade.BackpressureError{RetryAfter: 10 * time.Second, StatusCode: http.StatusServiceUnavailable})

		// when: the caller allows 3s
		_, err := given.gate.enter(t.Context(), given.clock.Add(3*time.Second))

		// then: the status that closed the gate is reported, without waiting
		var backpressure *arcade.BackpressureError
		require.ErrorAs(t, err, &backpressure)
		assert.Equal(t, http.StatusServiceUnavailable, backpressure.StatusCode)
		assert.Equal(t, 10*time.Second, backpressure.RetryAfter)
		assert.Empty(t, given.sleeps)
	})

	t.Run("a post that panicked does not hold the others forever", func(t *testing.T) {
		// given: a pause, and a router whose primary panics on the first post after it
		given := newRouterFixture(t, 1)
		given.primary.responses = []func() (*wdk.PostedTxID, error){
			func() (*wdk.PostedTxID, error) { panic("boom") },
			successResponse(),
		}
		given.router.gate.leave(gatePass{}, rateLimited(0))
		require.Panics(t, func() { given.broadcast() })

		// when:
		results := given.broadcast()

		// then: the next broadcast is not stuck behind the dead one
		require.Len(t, results, 1)
		require.NoError(t, results[0].Error)
	})
}
