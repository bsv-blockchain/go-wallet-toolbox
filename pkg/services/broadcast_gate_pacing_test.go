package services

import (
	"context"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"golang.org/x/time/rate"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// gateSimulation drives a real gate with workers that always have something to post, against
// a token bucket limiter behind a jittery network. It must run in a synctest bubble.
type gateSimulation struct {
	gate     *broadcastGate
	limiter  *rate.Limiter
	accepted atomic.Int64
	rejected atomic.Int64
	workers  sync.WaitGroup
}

// post sends one broadcast and reports whether it was accepted within the wait budget.
func (s *gateSimulation) post(ctx context.Context, budget time.Duration) bool {
	giveUpAt := time.Now().Add(budget)
	for {
		pass, err := s.gate.enter(ctx, giveUpAt)
		if err != nil {
			return false
		}
		time.Sleep(20*time.Millisecond + rand.N(20*time.Millisecond)) //nolint:gosec // simulated latency, not security
		if s.limiter.Allow() {
			time.Sleep(130*time.Millisecond + rand.N(300*time.Millisecond)) //nolint:gosec // simulated latency, not security
			s.accepted.Add(1)
			s.gate.leave(pass, nil)
			return true
		}
		s.rejected.Add(1)
		s.gate.leave(pass, rateLimited(time.Second))
	}
}

// start runs the workers until the returned function is called.
func (s *gateSimulation) start(ctx context.Context, workers int) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	for range workers {
		s.workers.Go(func() {
			for ctx.Err() == nil {
				s.post(ctx, defaultMaxBackpressureWait)
			}
		})
	}
	return func() {
		cancel()
		s.workers.Wait()
	}
}

func TestBroadcastGateHoversBelowTheLimit(t *testing.T) {
	tests := map[string]struct {
		perSecond      float64
		burst          int
		workers        int
		minUtilization float64
	}{
		"1 tx/s, 100 workers":                 {perSecond: 1, burst: 1, workers: 100, minUtilization: 0.80},
		"10 tx/s, 100 workers":                {perSecond: 10, burst: 10, workers: 100, minUtilization: 0.90},
		"10 tx/s, 10 workers":                 {perSecond: 10, burst: 10, workers: 10, minUtilization: 0.90},
		"10 tx/s without any burst allowance": {perSecond: 10, burst: 1, workers: 100, minUtilization: 0.65},
		"100 tx/s, 100 workers":               {perSecond: 100, burst: 100, workers: 100, minUtilization: 0.90},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// given:
				sim := &gateSimulation{
					gate:    newBroadcastGate(),
					limiter: rate.NewLimiter(rate.Limit(test.perSecond), test.burst),
				}

				// when: the workers start together and never run out of transactions
				stop := sim.start(t.Context(), test.workers)
				defer stop()
				time.Sleep(time.Minute)
				rejectedAtStart := sim.rejected.Load()
				time.Sleep(9 * time.Minute)
				utilization := float64(sim.accepted.Load()) / (test.perSecond * (10 * time.Minute).Seconds())
				rejectedLater := sim.rejected.Load() - rejectedAtStart

				// then: most of the limit is used, with a 429 only every now and then
				assert.GreaterOrEqual(t, utilization, test.minUtilization)
				assert.Less(t, rejectedLater, int64(9*10), "429s after the first minute")
			})
		})
	}
}

func TestBroadcastGateFollowsTheLimitDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// given: a gate that has learned a limit of 10 tx/s
		sim := &gateSimulation{gate: newBroadcastGate(), limiter: rate.NewLimiter(10, 10)}
		defer sim.start(t.Context(), 100)()
		time.Sleep(2 * time.Minute)

		// when: the limit drops, so that the learned spacing is shorter than a round trip
		sim.limiter.SetLimit(1)
		sim.limiter.SetBurst(1)
		time.Sleep(time.Minute)
		before := sim.accepted.Load()
		time.Sleep(5 * time.Minute)

		// then: the gate settles just below the new limit
		assert.GreaterOrEqual(t, sim.accepted.Load()-before, int64(5*60*8/10))
	})
}

func TestBroadcastGateOpensWhenTheLimitIsLifted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// given: a gate that has learned a limit of 5 tx/s
		sim := &gateSimulation{gate: newBroadcastGate(), limiter: rate.NewLimiter(5, 5)}
		defer sim.start(t.Context(), 100)()
		time.Sleep(2 * time.Minute)

		// when:
		sim.limiter.SetLimit(rate.Inf)
		time.Sleep(3 * time.Minute)
		before := sim.accepted.Load()
		time.Sleep(10 * time.Second)

		// then: only the latency holds the 100 workers back
		assert.Greater(t, sim.accepted.Load()-before, int64(10*250))
	})
}

func TestBroadcastGateLetsWaitingCallersGoFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// given: a backlog of background broadcasts under a limit of 2 tx/s
		sim := &gateSimulation{gate: newBroadcastGate(), limiter: rate.NewLimiter(2, 2)}
		defer sim.start(t.Context(), 100)()
		time.Sleep(time.Minute)

		// when: every 10s a caller broadcasts and waits for the result, at most 3s
		const callers = 30
		const limit = 3 * time.Second
		served := 0
		for range callers {
			time.Sleep(10 * time.Second)
			if sim.post(wdk.WithBroadcastWaitLimit(t.Context(), limit), limit) {
				served++
			}
		}

		// then: they do not queue behind the backlog; one may still run into a pause
		assert.GreaterOrEqual(t, served, callers*8/10)
	})
}
