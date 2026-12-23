package services

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/arcade"
)

const (
	// maxBackpressureStrikes bounds the doubling of the backoff step; 1s<<5 is already past
	// any sensible maxWait.
	maxBackpressureStrikes = 6

	// recoveryStreak is how many posts in a row the primary must accept, one at a time,
	// before the gate opens fully again after a pause.
	// ponytail: under a hard limit this still costs about one 429 per accepted post; pace
	// posts at a configured rate if that matters.
	recoveryStreak = 10
)

// broadcastGate paces every post to the primary broadcaster once it has pushed back with
// a 429 or 503. The pause is shared by all broadcasting goroutines, because the limit
// it signals belongs to the whole wallet (its API key or IP), not to one request: no post
// goes out before notBefore. After the pause the gate recovers: posts take turns, each
// waiting for the previous one's answer, until recoveryStreak of them were accepted in a
// row. Releasing every worker on the first success would send them all into the same limit.
type broadcastGate struct {
	mu        sync.Mutex
	notBefore time.Time
	// status is the HTTP status (429 or 503) that started the current pause.
	status int
	// strikes counts the pauses since the primary last accepted a post; each one doubles
	// the backoff step.
	strikes int
	// recovering is set by a pause and cleared after recoveryStreak accepted turns.
	recovering bool
	// streak counts the turns accepted in a row while recovering.
	streak int
	// turn is closed when the post whose turn it is gets its answer; nil when nobody's.
	turn chan struct{}

	// maxWait caps a single pause, however long the Retry-After hint.
	maxWait time.Duration
	now     func() time.Time
	// sleep is the context-aware wait; injectable for tests.
	sleep func(ctx context.Context, d time.Duration)
	// jitter spreads a backoff step; injectable for tests.
	jitter func(d time.Duration) time.Duration
}

func newBroadcastGate(maxWait time.Duration) *broadcastGate {
	return &broadcastGate{
		maxWait: maxWait,
		now:     time.Now,
		sleep:   sleepWithContext,
		jitter:  equalJitter,
	}
}

// enter blocks until a post may go out and reports whether it holds the turn of a
// recovering gate; the caller must then call leave with the post's outcome. When the post
// cannot go out by giveUpAt it returns a *arcade.BackpressureError with the status that
// closed the gate - at once if the pause is known to outlast it. It returns a
// context-wrapped error when ctx is done while waiting.
func (g *broadcastGate) enter(ctx context.Context, giveUpAt time.Time) (turn bool, err error) {
	for {
		g.mu.Lock()
		now := g.now()
		if wait := g.notBefore.Sub(now); wait > 0 {
			status := g.status
			g.mu.Unlock()
			if now.Add(wait).After(giveUpAt) {
				return false, &arcade.BackpressureError{RetryAfter: wait, StatusCode: status}
			}
			g.sleep(ctx, wait)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, fmt.Errorf("broadcast canceled while honoring backpressure: %w", ctxErr)
			}
			continue
		}
		if g.turn != nil {
			current, status := g.turn, g.status
			g.mu.Unlock()
			if err = waitForTurn(ctx, current, giveUpAt.Sub(now), status); err != nil {
				return false, err
			}
			continue
		}
		turn = g.recovering
		if turn {
			g.turn = make(chan struct{})
		}
		g.mu.Unlock()
		return turn, nil
	}
}

// waitForTurn waits until the post holding the turn is answered, for at most budget.
func waitForTurn(ctx context.Context, current <-chan struct{}, budget time.Duration, status int) error {
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-current:
		return nil
	case <-timer.C:
		return &arcade.BackpressureError{RetryAfter: backpressureBaseDelay, StatusCode: status}
	case <-ctx.Done():
		return fmt.Errorf("broadcast canceled while honoring backpressure: %w", ctx.Err())
	}
}

// leave records the outcome of a post that enter let through.
func (g *broadcastGate) leave(turn bool, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if turn {
		close(g.turn)
		g.turn = nil
	}

	var backpressure *arcade.BackpressureError
	switch {
	case errors.As(err, &backpressure):
		g.pause(turn, backpressure)
	case err == nil && turn:
		g.strikes = 0
		g.streak++
		if g.streak >= recoveryStreak {
			g.recovering = false
		}
	}
	// any other failure says nothing about the limit: it is the circuit breaker's job, and
	// a recovering gate just passes the turn on.
}

// pause closes the gate after a backpressure answer. Callers must hold g.mu.
func (g *broadcastGate) pause(turn bool, backpressure *arcade.BackpressureError) {
	now := g.now()
	if g.recovering && !turn {
		// the answer to a post sent before the current pause began: honor its hint,
		// but it is the same episode, not another strike.
		g.notBefore = later(g.notBefore, now.Add(min(backpressure.RetryAfter, g.maxWait)))
		return
	}
	g.strikes = min(g.strikes+1, maxBackpressureStrikes)
	step := g.jitter(backpressureBaseDelay << (g.strikes - 1))
	g.notBefore = now.Add(min(max(backpressure.RetryAfter, step), g.maxWait))
	g.status = backpressure.StatusCode
	g.recovering = true
	g.streak = 0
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
