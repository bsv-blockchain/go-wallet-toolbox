package services

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/arcade"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const (
	// maxBackpressureStrikes bounds the doubling of the backoff step; 1s<<5 is already past
	// any sensible maxWait.
	maxBackpressureStrikes = 6

	// probeRate (posts per second) is where the search for an unknown limit starts.
	probeRate = 1.0
	// probeStep is added to the rate per accepted post while the limit is unknown, or once
	// the rate got well past the last known one (it must have been raised): x1.5 a second.
	probeStep = 0.4
	// probeAgainAbove is how far (times the last known limit) the rate must get for that.
	probeAgainAbove = 1.15
	// probeBackoff cuts the rate on the 429 that ends a probe, which overshoots a lot.
	probeBackoff = 0.7
	// rateStep is added to the rate per accepted post near the known limit: +0.5% a second,
	// so that the limit is hit only every now and then.
	rateStep = 0.005
	// rateBackoff cuts the rate on a 429 near the known limit.
	rateBackoff = 0.9
	// minRate keeps the pacing from stalling; the doubling pause covers limits below it.
	minRate = 1.0 / 30
	// unlimitedRate is where pacing stops making a difference and the gate opens fully.
	unlimitedRate = 1000.0
)

// broadcastGate paces every post to the primary broadcaster once it has pushed back with
// a 429 or 503. It is shared by all broadcasting goroutines, because the limit belongs to the
// whole wallet (its API key or IP), not to one request. A push back does two things: no post
// goes out before notBefore, and later ones are spaced to stay just below the limit. The limit
// is not announced, so the gate learns it: the rate grows with every accepted post and is cut
// by every 429.
type broadcastGate struct {
	mu        sync.Mutex
	notBefore time.Time
	// status is the HTTP status (429 or 503) that started the last pause.
	status int
	// strikes counts the pauses in a row that were too short: the very first post after them
	// was pushed back again. Each one doubles the backoff step.
	strikes int
	// resumed is set once a post went out after the last pause.
	resumed bool
	// episode counts the pauses; an answer to a post sent before the last one is old news.
	episode int

	// rate is how many posts per second may go out; 0 means the gate is open.
	rate float64
	// limit is the rate at the last push back; 0 while unknown.
	limit float64
	// nextSlot is when the next post may go out at the current rate.
	nextSlot time.Time

	// front is held by the one post waiting for the next slot, the others queue for it in
	// order. back is queued for first by background posts, so that at most one of them is
	// ahead of a post whose caller waits for the result.
	front, back chan struct{}

	// maxWait caps a single pause, however long the Retry-After hint.
	maxWait time.Duration
	now     func() time.Time
	// sleep is the context-aware wait; injectable for tests.
	sleep func(ctx context.Context, d time.Duration)
	// jitter spreads a backoff step; injectable for tests.
	jitter func(d time.Duration) time.Duration
}

// gatePass is what enter gives to a post it lets through, to be handed to leave.
type gatePass struct {
	episode int
	// first is set for the first post after a pause: a push back then means that the pause
	// was too short, a push back to a later one that the posts are too close together.
	first bool
	// paced is set when the post had to wait for its slot: only then the rate is what
	// holds broadcasts back, and an accepted post is a reason to raise it.
	paced bool
}

func newBroadcastGate() *broadcastGate {
	return &broadcastGate{
		front:   make(chan struct{}, 1),
		back:    make(chan struct{}, 1),
		maxWait: defaultMaxBackpressureWait,
		now:     time.Now,
		sleep:   sleepWithContext,
		jitter:  equalJitter,
	}
}

// enter blocks until a post may go out; the caller must then call leave with the post's
// outcome. When the post cannot go out by giveUpAt it returns the closedError - at once if
// the pause is known to outlast it. It returns a context-wrapped error when ctx is done
// while waiting.
func (g *broadcastGate) enter(ctx context.Context, giveUpAt time.Time) (gatePass, error) {
	pass, wait := g.tryPass(gatePass{})
	if wait <= 0 {
		return pass, nil
	}
	if err := g.checkPause(giveUpAt); err != nil {
		return gatePass{}, err
	}

	if _, callerWaits := wdk.BroadcastWaitLimit(ctx); !callerWaits {
		if err := g.lineUp(ctx, g.back, giveUpAt); err != nil {
			return gatePass{}, err
		}
		defer func() { <-g.back }()
	}
	if err := g.lineUp(ctx, g.front, giveUpAt); err != nil {
		return gatePass{}, err
	}
	defer func() { <-g.front }()

	for {
		pass, wait = g.tryPass(pass)
		if wait <= 0 {
			return pass, nil
		}
		if g.now().Add(wait).After(giveUpAt) {
			return gatePass{}, g.closedError(wait, giveUpAt)
		}
		g.sleep(ctx, wait)
		if err := ctx.Err(); err != nil {
			return gatePass{}, fmt.Errorf("broadcast canceled while honoring backpressure: %w", err)
		}
	}
}

// tryPass takes the current slot, or reports how long to wait for the next one.
func (g *broadcastGate) tryPass(pass gatePass) (gatePass, time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now()
	if wait := later(g.notBefore, g.nextSlot).Sub(now); wait > 0 {
		pass.paced = true
		return pass, wait
	}
	if g.rate > 0 {
		g.nextSlot = now.Add(time.Duration(float64(time.Second) / g.rate))
	}
	pass.episode, pass.first = g.episode, !g.resumed
	g.resumed = true
	return pass, 0
}

// checkPause fails when the current pause outlasts giveUpAt, so that nobody queues in vain.
func (g *broadcastGate) checkPause(giveUpAt time.Time) error {
	g.mu.Lock()
	notBefore := g.notBefore
	g.mu.Unlock()
	if notBefore.After(giveUpAt) {
		return g.closedError(notBefore.Sub(g.now()), giveUpAt)
	}
	return nil
}

// closedError reports a post that could not go out by giveUpAt. It carries the status that
// started the pause only when the pause is what outlasts giveUpAt. Otherwise the primary takes
// posts and it is the gate that spaces them: a rate limit, never a failure of the primary,
// even if the spacing began with a 503.
func (g *broadcastGate) closedError(wait time.Duration, giveUpAt time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	status := http.StatusTooManyRequests
	if g.notBefore.After(giveUpAt) {
		status = g.status
	}
	return &arcade.BackpressureError{RetryAfter: wait, StatusCode: status}
}

// lineUp waits for its place in the line, until giveUpAt.
func (g *broadcastGate) lineUp(ctx context.Context, line chan struct{}, giveUpAt time.Time) error {
	timer := time.NewTimer(giveUpAt.Sub(g.now()))
	defer timer.Stop()
	select {
	case line <- struct{}{}:
		return nil
	case <-timer.C:
		return g.closedError(backpressureBaseDelay, giveUpAt)
	case <-ctx.Done():
		return fmt.Errorf("broadcast canceled while honoring backpressure: %w", ctx.Err())
	}
}

// leave records the outcome of a post that enter let through.
func (g *broadcastGate) leave(pass gatePass, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	var backpressure *arcade.BackpressureError
	switch {
	case errors.As(err, &backpressure):
		if pass.episode != g.episode {
			// the answer to a post sent before the current pause began: honor its hint,
			// but it is the same push back, not another strike.
			g.notBefore = later(g.notBefore, g.now().Add(min(backpressure.RetryAfter, g.maxWait)))
			return
		}
		if !pass.first {
			// the primary may not have answered the first post yet, so this cannot wait
			// for an accepted one: when posts are closer together than a round trip, the
			// push back always wins that race.
			g.strikes = 0
		}
		g.pause(backpressure)
		g.slowDown()
	case err == nil && pass.episode == g.episode && pass.paced:
		g.speedUp()
	}
	// any other failure says nothing about the limit: it is the circuit breaker's job.
}

// pause closes the gate after a backpressure answer. Callers must hold g.mu.
func (g *broadcastGate) pause(backpressure *arcade.BackpressureError) {
	g.strikes = min(g.strikes+1, maxBackpressureStrikes)
	step := g.jitter(backpressureBaseDelay << (g.strikes - 1))
	g.notBefore = g.now().Add(min(max(backpressure.RetryAfter, step), g.maxWait))
	g.status = backpressure.StatusCode
	g.episode++
	g.resumed = false
}

// slowDown lowers the rate after a backpressure answer. Callers must hold g.mu.
func (g *broadcastGate) slowDown() {
	if g.rate == 0 {
		g.rate, g.limit = probeRate, 0
		return
	}
	if g.strikes > 1 {
		// the last pause was too short; that says nothing about the rate.
		return
	}
	backoff := rateBackoff
	if g.probing() {
		backoff = probeBackoff
	}
	g.limit = g.rate
	g.rate = max(g.rate*backoff, minRate)
}

// speedUp raises the rate after an accepted post. Callers must hold g.mu.
func (g *broadcastGate) speedUp() {
	switch {
	case g.rate == 0:
	case g.probing():
		g.rate += probeStep
	default:
		g.rate += rateStep
	}
	if g.rate >= unlimitedRate {
		g.rate, g.limit = 0, 0
	}
}

// probing reports whether the gate is still searching for the limit. Callers must hold g.mu.
func (g *broadcastGate) probing() bool {
	return g.limit == 0 || g.rate > g.limit*probeAgainAbove
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// equalJitter returns a random duration in [d, 1.5d).
func equalJitter(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	return d + rand.N(d/2) //nolint:gosec // retry jitter, not security
}
