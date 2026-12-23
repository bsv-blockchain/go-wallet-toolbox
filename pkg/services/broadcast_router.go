package services

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/metrics"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/arc"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/arcade"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/bitails"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/circuitbreaker"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/servicequeue"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/whatsonchain"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const (
	// defaultMaxBackpressureWait caps a single backpressure pause of the primary, and is
	// how long one broadcast may wait in total for the primary to accept posts again
	// (unless the caller set a shorter wdk.WithBroadcastWaitLimit or deadline).
	defaultMaxBackpressureWait = 30 * time.Second

	// backpressureBaseDelay is the first step of the exponential backoff on
	// backpressure: 1s, 2s, 4s, 8s... (plus jitter), never shorter than Retry-After.
	backpressureBaseDelay = time.Second
)

// postBEEFMethod is the method name under which broadcast attempts are recorded.
const postBEEFMethod = "PostBEEF"

// errNoResult reports a broadcastTarget contract violation: post returned a
// nil result together with a nil error.
var errNoResult = errors.New("service returned no result")

// broadcastTarget is a single named broadcaster the router can use.
// post receives the transaction in every form a broadcaster takes (EF bytes, EF
// hex, raw tx bytes) so that targets with different broadcast inputs (PostEF vs
// PostTX) fit the same shape.
// post MUST return a non-nil result when err is nil.
type broadcastTarget struct {
	name string
	post func(ctx context.Context, tx *broadcastTx, txID string) (*wdk.PostedTxID, error)
}

// broadcastRouter routes each broadcast to the primary (Arcade) and fails over
// to the ordered failover targets only when the primary transport fails or its
// circuit breaker is open. A tx-level rejection (err == nil with an error in
// the result) is a final answer and never triggers failover.
type broadcastRouter struct {
	logger    *slog.Logger
	primary   broadcastTarget
	breaker   *circuitbreaker.CircuitBreaker
	failovers []broadcastTarget
	// maxBackpressureWait is how long one broadcast may wait for the primary to accept
	// posts again after it pushed back (default 30s).
	maxBackpressureWait time.Duration
	// gate holds every post to the primary back while it applies backpressure.
	gate *broadcastGate
	// history records every broadcast attempt; nil records nothing.
	history *servicequeue.CallHistory
}

// post calls the target and records the attempt in the call history and the services metrics.
func (r *broadcastRouter) post(ctx context.Context, target broadcastTarget, tx *broadcastTx, txID string) (*wdk.PostedTxID, error) {
	start := time.Now()
	posted, err := target.post(ctx, tx, txID)
	recorded := err
	if err == nil && posted == nil {
		recorded = errNoResult
	}
	r.history.Record(postBEEFMethod, target.name, start, recorded)
	servicequeue.RecordCallMetric(ctx, postBEEFMethod, target.name, recorded)
	metrics.RecordBroadcastAttempt(ctx, target.name, broadcastOutcome(posted, recorded), time.Since(start))
	return posted, err
}

// broadcastOutcome classifies one broadcast attempt into a bounded metric label: the
// tx-level result when the service answered, else the kind of transport failure.
func broadcastOutcome(posted *wdk.PostedTxID, err error) string {
	var backpressure *arcade.BackpressureError
	switch {
	case err == nil:
		return string(posted.Result)
	case errors.As(err, &backpressure) && backpressure.RateLimited():
		return "rate_limited"
	case errors.As(err, &backpressure):
		return "backpressure"
	case isContextError(err):
		return "canceled"
	default:
		return "transport_error"
	}
}

// newBroadcastRouter assembles the router with Arcade as the primary and the
// fixed failover order TAAL ARC -> GorillaPool ARC -> WhatsOnChain -> Bitails,
// skipping services that are not configured (nil).
func newBroadcastRouter(
	logger *slog.Logger,
	breaker *circuitbreaker.CircuitBreaker,
	arcadeService *arcade.Service,
	arcService *arc.Service,
	arcGorillaPoolService *arc.Service,
	wocService *whatsonchain.WhatsOnChain,
	bitailsService *bitails.Bitails,
) *broadcastRouter {
	router := &broadcastRouter{
		logger:  logging.Child(logger, "broadcast-router"),
		breaker: breaker,
		primary: broadcastTarget{
			name: defs.ArcadeServiceName,
			post: func(ctx context.Context, tx *broadcastTx, txID string) (*wdk.PostedTxID, error) {
				return arcadeService.PostEFBytes(ctx, tx.ef, txID)
			},
		},
		maxBackpressureWait: defaultMaxBackpressureWait,
		gate:                newBroadcastGate(defaultMaxBackpressureWait),
	}

	if arcService != nil {
		router.failovers = append(router.failovers, arcFailoverTarget(arcService))
	}
	if arcGorillaPoolService != nil {
		router.failovers = append(router.failovers, arcFailoverTarget(arcGorillaPoolService))
	}
	if wocService != nil {
		router.failovers = append(router.failovers, broadcastTarget{
			name: whatsonchain.ServiceName,
			post: func(ctx context.Context, tx *broadcastTx, _ string) (*wdk.PostedTxID, error) {
				return resultAsTransportOutcome(wocService.PostTX(ctx, tx.rawTx))
			},
		})
	}
	if bitailsService != nil {
		router.failovers = append(router.failovers, broadcastTarget{
			name: bitails.ServiceName,
			post: func(ctx context.Context, tx *broadcastTx, _ string) (*wdk.PostedTxID, error) {
				return resultAsTransportOutcome(bitailsService.PostTX(ctx, tx.rawTx))
			},
		})
	}

	return router
}

// broadcast routes one tx. It returns results for every service actually
// attempted (happy path: exactly one - Arcade). It never returns an empty
// slice: when nothing can be attempted (circuit open, no failovers configured)
// a final error result for the primary is returned instead.
func (r *broadcastRouter) broadcast(ctx context.Context, tx *broadcastTx, txID string) []*wdk.PostFromBEEFServiceResult {
	if !r.breaker.Allow(ctx) {
		r.recordFailover(ctx, metrics.FailoverReasonCircuitOpen)
		r.logger.WarnContext(
			ctx, "primary broadcaster circuit is open, failing over",
			slog.String("txID", txID),
			slog.String("service", r.primary.name),
		)
		return r.runFailovers(ctx, tx, txID, nil)
	}

	results, done := r.tryPrimary(ctx, tx, txID)
	if done {
		return results
	}
	r.recordFailover(ctx, metrics.FailoverReasonPrimaryFailed)
	return r.runFailovers(ctx, tx, txID, results)
}

// recordFailover counts a broadcast routed away from the primary. Without failover
// targets nothing is routed away, so nothing is counted.
func (r *broadcastRouter) recordFailover(ctx context.Context, reason string) {
	if len(r.failovers) > 0 {
		metrics.RecordBroadcastFailover(ctx, reason)
	}
}

// tryPrimary attempts the primary broadcaster through the backpressure gate. It returns
// (results, true) when the outcome is final (success, context cancellation, a tx-level
// rejection, or a rate limit that outlived the wait budget). It returns (results, false)
// when the primary transport failed and the caller should continue with the failover chain.
func (r *broadcastRouter) tryPrimary(ctx context.Context, tx *broadcastTx, txID string) ([]*wdk.PostFromBEEFServiceResult, bool) {
	posted, err := r.postPrimary(ctx, tx, txID)

	if err == nil && posted == nil {
		// the primary broke the broadcastTarget contract (nil result, nil error):
		// treat it as a transport failure so the failover chain still runs.
		err = errNoResult
	}

	if err == nil {
		r.breaker.RecordSuccess(ctx)
		return []*wdk.PostFromBEEFServiceResult{targetResult(r.primary.name, posted)}, true
	}

	var backpressure *arcade.BackpressureError
	if errors.As(err, &backpressure) && backpressure.RateLimited() {
		// 429: Arcade is healthy and this wallet is over its rate limit. Not a service
		// failure, so it must not count against the circuit breaker, and failing over
		// would only route around the limit the operator chose (and lose Arcade's
		// status events). The tx stays retryable and is posted again later.
		r.logger.WarnContext(
			ctx, "primary broadcaster still rate limited after the wait budget, leaving tx for retry",
			slog.String("txID", txID),
			slog.String("service", r.primary.name),
			slog.String("error", err.Error()),
		)
		return []*wdk.PostFromBEEFServiceResult{{Name: r.primary.name, Error: err}}, true
	}

	if isContextError(err) {
		// the caller went away mid-broadcast: not a service failure, so it must
		// not count against the circuit breaker. With a dead context the
		// failovers cannot succeed either, so stop here.
		r.logger.InfoContext(
			ctx, "primary broadcast canceled by the caller",
			slog.String("txID", txID),
			slog.String("service", r.primary.name),
			slog.String("error", err.Error()),
		)
		return []*wdk.PostFromBEEFServiceResult{{Name: r.primary.name, Error: err}}, ctx.Err() != nil
	}

	// transport failure (or 503 backpressure that outlived the wait budget): count it and fail over
	r.breaker.RecordFailure(ctx)
	r.logger.WarnContext(
		ctx, "primary broadcaster failed, failing over",
		slog.String("txID", txID),
		slog.String("service", r.primary.name),
		slog.String("error", err.Error()),
	)
	return []*wdk.PostFromBEEFServiceResult{{Name: r.primary.name, Error: err}}, false
}

// postPrimary posts to the primary through the gate, posting again while the primary
// answers with backpressure (429/503). It gives up once the gate would stay closed past
// the broadcast's wait budget, returning a *arcade.BackpressureError.
func (r *broadcastRouter) postPrimary(ctx context.Context, tx *broadcastTx, txID string) (*wdk.PostedTxID, error) {
	giveUpAt := r.giveUpAt(ctx)
	for {
		turn, err := r.gate.enter(ctx, giveUpAt)
		if err != nil {
			return nil, err
		}
		posted, err := r.postThroughGate(ctx, turn, tx, txID)

		var backpressure *arcade.BackpressureError
		if !errors.As(err, &backpressure) {
			return posted, err
		}
		r.logger.InfoContext(
			ctx, "primary broadcaster applied backpressure, pausing broadcasts",
			slog.String("txID", txID),
			slog.Int("statusCode", backpressure.StatusCode),
			slog.Duration("retryAfter", backpressure.RetryAfter),
			slog.Bool("recovering", turn),
		)
	}
}

// postThroughGate posts to the primary after gate.enter and reports the outcome to the gate,
// also when the post panics: a turn that is never given back would hold every broadcast forever.
func (r *broadcastRouter) postThroughGate(ctx context.Context, turn bool, tx *broadcastTx, txID string) (*wdk.PostedTxID, error) {
	outcome := errNoResult // what a panicking post reports
	defer func() { r.gate.leave(turn, outcome) }()
	posted, err := r.post(ctx, r.primary, tx, txID)
	outcome = err
	return posted, err
}

// giveUpAt is when a broadcast stops waiting for the primary to accept posts again: after
// maxBackpressureWait, the caller's wdk.WithBroadcastWaitLimit, or the ctx deadline,
// whichever comes first.
func (r *broadcastRouter) giveUpAt(ctx context.Context) time.Time {
	budget := r.maxBackpressureWait
	if limit, ok := wdk.BroadcastWaitLimit(ctx); ok {
		budget = min(budget, limit)
	}
	giveUpAt := r.gate.now().Add(budget)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(giveUpAt) {
		giveUpAt = deadline
	}
	return giveUpAt
}

// runFailovers iterates failover targets sequentially, stopping at the first success.
// It returns partialResults (accumulated primary error results) plus the winning failover result,
// or all error results if every target fails. It never returns an empty slice.
func (r *broadcastRouter) runFailovers(ctx context.Context, tx *broadcastTx, txID string, partialResults []*wdk.PostFromBEEFServiceResult) []*wdk.PostFromBEEFServiceResult {
	for _, target := range r.failovers {
		posted, err := r.post(ctx, target, tx, txID)
		if err == nil && posted == nil {
			// the target broke the broadcastTarget contract (nil result, nil error):
			// report it as a failure so the chain moves on to the next target.
			err = errNoResult
		}
		if err == nil {
			r.logger.InfoContext(
				ctx, "failover broadcaster succeeded",
				slog.String("txID", txID),
				slog.String("service", target.name),
			)
			return append(partialResults, targetResult(target.name, posted))
		}
		r.logger.WarnContext(
			ctx, "failover broadcaster failed",
			slog.String("txID", txID),
			slog.String("service", target.name),
			slog.String("error", err.Error()),
		)
		partialResults = append(partialResults, &wdk.PostFromBEEFServiceResult{Name: target.name, Error: err})
	}

	if len(partialResults) == 0 {
		// circuit open and no failover targets configured: never return zero results,
		// the storage layer needs an error result to keep the tx retryable.
		partialResults = append(partialResults, &wdk.PostFromBEEFServiceResult{
			Name:  r.primary.name,
			Error: errors.New("broadcast skipped: circuit open and no failover targets configured"),
		})
	}
	return partialResults
}

// isContextError reports whether err was caused by context cancellation or an
// exceeded deadline - i.e. the caller went away, which says nothing about the
// health of the broadcaster.
func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// arcFailoverTarget adapts an ARC service for the failover chain, routing its
// result through resultAsTransportOutcome.
func arcFailoverTarget(svc *arc.Service) broadcastTarget {
	return broadcastTarget{
		name: svc.Name(),
		post: func(ctx context.Context, tx *broadcastTx, txID string) (*wdk.PostedTxID, error) {
			return resultAsTransportOutcome(svc.PostEF(ctx, tx.efHex(), txID))
		},
	}
}

// resultAsTransportOutcome converts a result-level error into a Go error so
// that the failover chain keeps going. arc.PostEF, whatsonchain.PostTX and
// bitails.PostTX never return a Go error - they fold every failure (including
// transport errors like "service is unreachable") into the result's Error
// field, which would otherwise wrongly "win" the chain (err == nil stops it).
//
// A DoubleSpend verdict is the one exception: it is a final answer about the
// tx itself, not a service failure. Hint verdicts too (e.g. WhatsOnChain's
// missing-inputs answer sets DoubleSpend with no Error) intentionally stop
// the chain here - they are fed into the confirmDoubleSpends verification
// downstream, and broadcasting a possibly-conflicting tx to even more
// services would be exactly the spraying this design forbids.
func resultAsTransportOutcome(posted *wdk.PostedTxID, err error) (*wdk.PostedTxID, error) {
	if err != nil {
		return nil, err
	}
	if posted != nil && posted.Error != nil && !posted.DoubleSpend {
		return nil, posted.Error
	}
	return posted, nil
}

// targetResult wraps a single posted-tx result into a named service result.
// A nil result with no error breaks the broadcastTarget contract; the callers
// turn it into errNoResult before getting here, but it stays folded into an
// error result defensively instead of panicking.
func targetResult(name string, posted *wdk.PostedTxID) *wdk.PostFromBEEFServiceResult {
	if posted == nil {
		return &wdk.PostFromBEEFServiceResult{Name: name, Error: errNoResult}
	}
	return &wdk.PostFromBEEFServiceResult{
		Name:             name,
		PostedBEEFResult: &wdk.PostedBEEF{TxIDResults: []wdk.PostedTxID{*posted}},
	}
}

// sleepWithContext waits for d or until ctx is done, whichever comes first.
func sleepWithContext(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
