package service

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"go.opentelemetry.io/otel/trace"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/eventqueue"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/txutils"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const (
	// BackgroundBroadcasterWorkerCount is the default number of workers that
	// process broadcast items.
	//
	// Worker count is the ceiling on network acceptance for delayed broadcast,
	// and therefore on any throughput that depends on outputs becoming
	// spendable: an output is only marked spendable once its transaction is
	// accepted by the network (see actions.updateSingleTx). At ~300ms per post
	// this default sustains only ~33 tx/s, which a high-rate workload will
	// overflow — its queued transactions then fall back to the far slower
	// send_waiting cron and risk being aborted by the abandon sweep. Deployments
	// expecting that load raise it via Sizing (the throughput strategy does).
	//
	// The default stays small because every storage provider starts this pool
	// eagerly, including the many short-lived ones a test suite creates.
	BackgroundBroadcasterWorkerCount = 10

	// BackgroundBroadcasterChannelSize is the default buffer size for the
	// broadcast channel. Add() drops to the cron fallback once it is full.
	BackgroundBroadcasterChannelSize = 1000

	// defaultUnknownParentWait bounds how long a child waits for an unconfirmed
	// parent this pool has never been asked to broadcast but which the database
	// still shows as waiting to be sent. That is either the race this gating
	// exists for — the parent's change became spendable a moment before the
	// parent itself was enqueued — or a parent that overflowed to the send_waiting
	// cron. The wait only has to cover the race; past it the child follows its
	// parent to the cron. A parent that already went out by another path is not
	// waited for at all.
	defaultUnknownParentWait = 500 * time.Millisecond

	// defaultPostedRetention is how long posted and enqueued txids are remembered
	// for the benefit of children that reference them. It only has to cover the
	// gap between a parent's POST and the arrival of a child that spends it —
	// normally milliseconds — so a generous window still bounds those sets to the
	// transactions of that window rather than the process lifetime. Forgetting a
	// parent early costs a child a short wait, never correctness.
	defaultPostedRetention = 2 * time.Hour

	// defaultSweepInterval is how often parked children are re-checked for an
	// expired parent wait (and the posted/enqueued sets pruned).
	defaultSweepInterval = 250 * time.Millisecond
)

// Sizing configures the broadcaster's capacity. Zero values select the
// defaults above.
type Sizing struct {
	Workers     int
	ChannelSize int
	// UnknownParentWait bounds how long a child is held waiting for an unconfirmed
	// parent that this pool has not been asked to post but that is still waiting
	// to be sent. Zero selects the default.
	UnknownParentWait time.Duration
	// PostedRetention bounds how long posted and enqueued txids are remembered for
	// the benefit of children that arrive later. Zero selects the default.
	PostedRetention time.Duration
	// SweepInterval is how often parked children are re-checked. Zero selects the
	// default.
	SweepInterval time.Duration
}

func (s Sizing) workers() int {
	if s.Workers <= 0 {
		return BackgroundBroadcasterWorkerCount
	}
	return s.Workers
}

func (s Sizing) channelSize() int {
	if s.ChannelSize <= 0 {
		return BackgroundBroadcasterChannelSize
	}
	return s.ChannelSize
}

func (s Sizing) unknownParentWait() time.Duration {
	if s.UnknownParentWait <= 0 {
		return defaultUnknownParentWait
	}
	return s.UnknownParentWait
}

func (s Sizing) postedRetention() time.Duration {
	if s.PostedRetention <= 0 {
		return defaultPostedRetention
	}
	return s.PostedRetention
}

func (s Sizing) sweepInterval() time.Duration {
	if s.SweepInterval <= 0 {
		return defaultSweepInterval
	}
	return s.SweepInterval
}

// parentWaitingForSendStatuses are the statuses of a parent that has not reached
// the network yet but will be posted - here, or by the send_waiting cron, which
// sweeps exactly these. A child of such a parent must not go out first.
var parentWaitingForSendStatuses = []wdk.ProvenTxReqStatus{
	wdk.ProvenTxStatusUnsent,
	wdk.ProvenTxStatusSending,
}

type broadcaster interface {
	BackgroundBroadcast(ctx context.Context, beef *transaction.Beef, txIDs []string) ([]wdk.ReviewActionResult, error)
	// KnownTxStatuses returns the stored status of each given txid; a txid without
	// a record is absent from the map.
	KnownTxStatuses(ctx context.Context, txIDs []string) (map[string]wdk.ProvenTxReqStatus, error)
}

type BackgroundBroadcaster struct {
	sizing           Sizing
	ctx              context.Context
	cancel           context.CancelFunc
	broadcastChannel chan broadcastItem
	wg               sync.WaitGroup
	logger           *slog.Logger
	broadcastHandler broadcaster

	// txBroadcastedEvents feeds the optional subscriber channel. It never blocks
	// the workers and never drops an event while the broadcaster runs.
	txBroadcastedEvents        *eventqueue.Queue[wdk.CurrentTxStatus]
	releaseTxBroadcastedEvents func(ctx context.Context)

	// Dependency ordering: Arcade forwards to Teranode in the order it receives
	// transactions, so a child that spends an unconfirmed parent must be POSTed
	// after that parent — otherwise Teranode rejects the child (its input isn't
	// in the UTXO set yet). Because parent and child arrive as independent
	// concurrent items drained by many workers, we gate here: a child is held
	// until every unconfirmed parent it spends has been posted.
	depMu sync.Mutex
	// enqueued holds txids this pool has been asked to broadcast and did not leave to
	// the send_waiting cron, posted those whose Arcade POST returned successfully.
	// Together they answer "will this parent be posted here, and has it been?" — the
	// two questions gating a child.
	enqueued txidSet
	posted   txidSet
	waiting  map[string][]broadcastItem // children parked under an unposted parent txid
	// parked is the number of items in waiting, as of the last sweep.
	parked int

	// requeueQueue holds items whose parent has been posted until the dispatcher
	// can put them back on broadcastChannel.
	requeueMu    sync.Mutex
	requeueQueue []broadcastItem
	requeueWake  chan struct{}

	stopOnce sync.Once
}

// txidSet remembers txids for a bounded time window. Entries are appended in
// ascending time order, so pruning walks the front of the slice and costs only
// what it removes instead of scanning everything remembered — the set must not
// grow with the lifetime transaction volume of a long-lived storage service.
type txidSet struct {
	at    map[string]time.Time
	order []txidAt
}

type txidAt struct {
	txID string
	at   time.Time
}

func newTxidSet() txidSet {
	return txidSet{at: make(map[string]time.Time)}
}

func (s *txidSet) add(txID string, now time.Time) {
	s.at[txID] = now
	s.order = append(s.order, txidAt{txID: txID, at: now})
}

func (s *txidSet) has(txID string) bool {
	_, ok := s.at[txID]
	return ok
}

// remove forgets a txid; prune skips its leftover order entry.
func (s *txidSet) remove(txID string) {
	delete(s.at, txID)
}

// prune drops every txid added at or before cutoff.
func (s *txidSet) prune(cutoff time.Time) {
	pruned := 0
	for ; pruned < len(s.order); pruned++ {
		entry := s.order[pruned]
		if entry.at.After(cutoff) {
			break
		}
		// A re-added txid has a newer map timestamp and a later order entry; drop it
		// only when this entry is the newest one for that txid.
		if at, ok := s.at[entry.txID]; ok && !at.After(entry.at) {
			delete(s.at, entry.txID)
		}
	}
	if pruned > 0 {
		s.order = append(s.order[:0], s.order[pruned:]...)
	}
}

type broadcastItem struct {
	beef  *transaction.Beef
	txIDs []string
	// parkedAt is when the item was first held for a parent, and zero until then:
	// the parent wait must measure time spent waiting for a parent, not time spent
	// queued behind other work. Starting the clock at Add() time would let a
	// backlog (posts slower than creates — the high-TPS regime this gating exists
	// for) expire the wait before a worker ever inspects the item, force-posting
	// the child out of order.
	parkedAt time.Time
	// spanCtx is the span of the request that queued the item, so that the background
	// post and its logs join that request's trace. Invalid when tracing is off.
	spanCtx trace.SpanContext
}

func NewBackgroundBroadcaster(ctx context.Context, parentLogger *slog.Logger, broadcastHandler broadcaster, txBroadcastedChannel chan<- wdk.CurrentTxStatus, sizing Sizing) *BackgroundBroadcaster {
	bbContext, cancel := context.WithCancel(ctx)
	logger := logging.Child(parentLogger, "BackgroundBroadcaster")
	logger.InfoContext(ctx, "BackgroundBroadcaster", "workers", sizing.workers(), "channelSize", sizing.channelSize())
	txBroadcastedEvents, releaseTxBroadcastedEvents := eventqueue.Acquire(eventqueue.StreamTxBroadcasted, txBroadcastedChannel, logger)
	return &BackgroundBroadcaster{
		sizing:                     sizing,
		ctx:                        bbContext,
		cancel:                     cancel,
		broadcastChannel:           make(chan broadcastItem, sizing.channelSize()),
		logger:                     logger,
		broadcastHandler:           broadcastHandler,
		txBroadcastedEvents:        txBroadcastedEvents,
		releaseTxBroadcastedEvents: releaseTxBroadcastedEvents,
		enqueued:                   newTxidSet(),
		posted:                     newTxidSet(),
		waiting:                    make(map[string][]broadcastItem),
		requeueWake:                make(chan struct{}, 1),
	}
}

func (bb *BackgroundBroadcaster) Start() {
	for i := 0; i < bb.sizing.workers(); i++ {
		bb.wg.Add(1)
		go bb.worker()
	}
	bb.wg.Add(1)
	go bb.parentWaitSweeper()
	bb.wg.Add(1)
	go bb.requeueDispatcher()
}

// Stop stops the workers and drains the tx-broadcasted event queue. The drain
// waits for the subscriber to read the backlog until ctx is done, after which
// nothing sends to the subscriber channel and its owner may close it.
func (bb *BackgroundBroadcaster) Stop(ctx context.Context) {
	bb.stopOnce.Do(func() {
		bb.cancel()
		bb.wg.Wait()
		close(bb.broadcastChannel)
		bb.releaseTxBroadcastedEvents(ctx)
	})
}

func (bb *BackgroundBroadcaster) Add(ctx context.Context, beef *transaction.Beef, txIDs []string) (added bool) {
	bb.logger.InfoContext(ctx, "Adding new beef to delayed broadcast", "txIDs", txIDs)
	if bb.parkedFull() {
		return false
	}
	item := broadcastItem{beef: beef, txIDs: txutils.ParentsFirst(beef, txIDs), spanCtx: trace.SpanContextFromContext(ctx)}
	// Remembered before it is queued: a worker may be done with it before Add returns.
	newlyEnqueued := bb.markEnqueued(item.txIDs)
	select {
	case bb.broadcastChannel <- item:
		return true
	default:
		// What overflows to the cron fallback is not going to be posted here, and
		// children must not wait for it. What an earlier item still holds is.
		bb.forget(newlyEnqueued)
		return false
	}
}

// parkedFull reports whether as many children wait for their parents as the queue holds.
// Parked items have left the queue, so without this a long backlog would not be bounded.
func (bb *BackgroundBroadcaster) parkedFull() bool {
	bb.depMu.Lock()
	defer bb.depMu.Unlock()
	return bb.parked >= bb.sizing.channelSize()
}

// HasSubscriber reports whether broadcast status events are delivered to anyone,
// so callers can skip building events nobody reads.
func (bb *BackgroundBroadcaster) HasSubscriber() bool {
	return bb != nil && bb.txBroadcastedEvents != nil
}

// PublishTxStatuses publishes statuses on the broadcasted-tx channel, in the same
// ordered stream as the broadcast outcomes. It is a no-op without a subscriber.
func (bb *BackgroundBroadcaster) PublishTxStatuses(statuses []wdk.CurrentTxStatus) {
	if !bb.HasSubscriber() {
		return
	}
	for _, status := range statuses {
		bb.txBroadcastedEvents.Publish(status)
	}
}

// QueueStats reports the delayed-broadcast queue occupancy. It is read by the
// metrics exporter, so it must stay allocation-free and lock-free: len/cap on a
// buffered channel are both.
func (bb *BackgroundBroadcaster) QueueStats() (depth, capacity int) {
	if bb == nil {
		return 0, 0
	}
	return len(bb.broadcastChannel), cap(bb.broadcastChannel)
}

// markEnqueued remembers the txids and returns those that were not remembered yet.
func (bb *BackgroundBroadcaster) markEnqueued(txIDs []string) (newlyEnqueued []string) {
	now := time.Now()
	bb.depMu.Lock()
	defer bb.depMu.Unlock()
	for _, txID := range txIDs {
		if !bb.enqueued.has(txID) {
			newlyEnqueued = append(newlyEnqueued, txID)
		}
		bb.enqueued.add(txID, now)
	}
	return newlyEnqueued
}

func (bb *BackgroundBroadcaster) forget(txIDs []string) {
	bb.depMu.Lock()
	defer bb.depMu.Unlock()
	for _, txID := range txIDs {
		bb.enqueued.remove(txID)
	}
}

func (bb *BackgroundBroadcaster) worker() {
	defer bb.wg.Done()

	for {
		select {
		case <-bb.ctx.Done():
			return
		case item, ok := <-bb.broadcastChannel:
			if !ok {
				return
			}
			bb.process(item)
		}
	}
}

// process posts the item once its unconfirmed parents have been posted, parking
// it otherwise. Nothing bypasses the gate: a child whose parent does not get
// posted here is handed to the send_waiting cron, never posted ahead of it.
func (bb *BackgroundBroadcaster) process(item broadcastItem) {
	if bb.park(&item) {
		return
	}

	// The per-tx outcome is logged by the broadcast handler, under this context.
	ctx := trace.ContextWithSpanContext(bb.ctx, item.spanCtx)
	rateLimited, failed, err := bb.broadcast(ctx, &item)
	if err != nil {
		bb.logger.ErrorContext(ctx, "Failed to broadcast transaction", "error", err, "txIDs", item.txIDs)
		failed = item.txIDs
	}
	bb.markPostedAndRelease(slices.DeleteFunc(slices.Clone(item.txIDs), func(txID string) bool {
		return slices.Contains(rateLimited, txID) || slices.Contains(failed, txID)
	}))
	// The failed transactions stay waiting in the database and the send_waiting
	// cron retries them; their children follow them there.
	bb.deferChildrenOf(failed)
	if len(rateLimited) > 0 {
		// Not posted, and no outcome yet: they go back to the queue, and their children
		// stay parked. The broadcast itself waits for the rate limit, so this does not spin.
		bb.logger.InfoContext(ctx, "broadcaster rate limit reached, requeueing transactions", "txIDs", rateLimited)
		item.txIDs = rateLimited
		bb.requeue([]broadcastItem{item})
	}
}

// park holds the item under the first unconfirmed parent it spends that has not
// been posted yet, reporting whether it was parked. Parents this pool was never
// asked to post are first looked up in the database, so a child is not held for
// a parent that already went out by another path. The wait clock starts on the
// first park, so an item re-parked under a second parent does not start over.
func (bb *BackgroundBroadcaster) park(item *broadcastItem) bool {
	bb.depMu.Lock()
	parents := bb.unpostedParentsLocked(*item)
	unknown := slices.DeleteFunc(slices.Clone(parents), bb.enqueued.has)
	bb.depMu.Unlock()
	if len(parents) == 0 {
		return false
	}
	if len(unknown) > 0 {
		bb.recordParentsAlreadyOut(unknown)
	}

	// Re-evaluate: the lookup may have cleared parents, and a parent may have been
	// posted while the lock was released.
	bb.depMu.Lock()
	parents = bb.unpostedParentsLocked(*item)
	if len(parents) == 0 {
		bb.depMu.Unlock()
		return false
	}
	parent := parents[0]
	if item.parkedAt.IsZero() {
		item.parkedAt = time.Now()
	}
	bb.waiting[parent] = append(bb.waiting[parent], *item)
	bb.depMu.Unlock()

	bb.logger.DebugContext(bb.ctx, "holding child until parent is posted", "parent", parent, "txIDs", item.txIDs)
	return true
}

// unpostedParentsLocked returns the txids of the unconfirmed parents that this
// item spends and that have not been posted yet; none means it is ready.
//
// Note that posted is local to this broadcaster's delayed pool, not global
// network state: a parent posted by the non-delayed path, by the send_waiting
// cron fallback, or by a previous process lifetime is absent from it until
// recordParentsAlreadyOut learns it from the database.
//
// Caller must hold depMu.
func (bb *BackgroundBroadcaster) unpostedParentsLocked(item broadcastItem) []string {
	if item.beef == nil {
		return nil
	}
	subjects := make(map[string]struct{}, len(item.txIDs))
	for _, txID := range item.txIDs {
		subjects[txID] = struct{}{}
	}
	var parents []string
	for _, txID := range item.txIDs {
		parents = bb.appendUnpostedParentsOfLocked(parents, item.beef, txID, subjects)
	}
	return parents
}

// appendUnpostedParentsOfLocked appends the gate-worthy parents of a single
// subject transaction. A parent is gate-worthy only when it is present in the
// beef as a raw, un-mined transaction (transaction.RawTx): a mined parent
// (RawTxAndBumpIndex) is already in the UTXO set, and a txid-only / absent parent
// is not something this broadcaster is responsible for. A parent that is itself a
// subject of the same item is not gate-worthy either — ParentsFirst ordered it
// ahead of its children, so it goes upstream first within the same request.
// Caller must hold depMu.
func (bb *BackgroundBroadcaster) appendUnpostedParentsOfLocked(parents []string, beef *transaction.Beef, txID string, subjects map[string]struct{}) []string {
	tx := txutils.BeefTx(beef, txID)
	if tx == nil {
		return parents
	}
	for _, in := range tx.Inputs {
		if in.SourceTXID == nil {
			continue
		}
		parentID := in.SourceTXID.String()
		if _, ok := subjects[parentID]; ok {
			continue // posted by this very item, ahead of this child
		}
		if bb.posted.has(parentID) {
			continue
		}
		parentBeefTx := beef.Transactions[*in.SourceTXID]
		if parentBeefTx == nil || parentBeefTx.DataFormat != transaction.RawTx {
			continue // absent, txid-only, or mined (bump) parent → no gating
		}
		if !slices.Contains(parents, parentID) {
			parents = append(parents, parentID)
		}
	}
	return parents
}

// recordParentsAlreadyOut looks the given parents up in the database and marks
// as posted every one that is not waiting to be sent: it went out by another path
// (the non-delayed path, the send_waiting cron, an internalize, an earlier
// process lifetime), failed for good, or is not this wallet's to send at all. A
// parent still waiting to be sent is left unposted, so its children keep waiting
// for it. If the lookup fails nothing is marked, which errs on the side of order.
func (bb *BackgroundBroadcaster) recordParentsAlreadyOut(parentIDs []string) {
	statuses, err := bb.broadcastHandler.KnownTxStatuses(bb.ctx, parentIDs)
	if err != nil {
		bb.logger.WarnContext(bb.ctx, "cannot look up parent statuses; holding children", "error", err, "parents", parentIDs)
		return
	}

	now := time.Now()
	bb.depMu.Lock()
	defer bb.depMu.Unlock()
	for _, parentID := range parentIDs {
		if status, ok := statuses[parentID]; ok && slices.Contains(parentWaitingForSendStatuses, status) {
			continue
		}
		bb.posted.add(parentID, now)
	}
}

// deferChildrenOf drops the children parked under the given parents, leaving
// them to the send_waiting cron, which posts them after their parents.
func (bb *BackgroundBroadcaster) deferChildrenOf(parentIDs []string) {
	bb.depMu.Lock()
	deferred := make(map[string][]broadcastItem)
	for _, parentID := range parentIDs {
		if children, ok := bb.waiting[parentID]; ok {
			deferred[parentID] = children
			delete(bb.waiting, parentID)
		}
		bb.enqueued.remove(parentID)
	}
	bb.forgetLocked(deferred)
	bb.depMu.Unlock()

	bb.logDeferred(deferred, "parent broadcast failed")
}

// forgetLocked records that the deferred children will not be posted here, so that their own
// children do not wait for them. Caller must hold depMu.
func (bb *BackgroundBroadcaster) forgetLocked(deferred map[string][]broadcastItem) {
	for _, children := range deferred {
		for _, child := range children {
			for _, txID := range child.txIDs {
				bb.enqueued.remove(txID)
			}
		}
	}
}

// logDeferred reports children handed to the send_waiting cron. Nothing else has
// to happen to them: they were never claimed, so they are still waiting to be
// sent in the database, and the cron sweeps them oldest-first - after their
// parents.
func (bb *BackgroundBroadcaster) logDeferred(deferred map[string][]broadcastItem, reason string) {
	for parentID, children := range deferred {
		for _, child := range children {
			bb.logger.InfoContext(bb.ctx, "deferring child to send_waiting: parent not posted here",
				"reason", reason, "parent", parentID, "txIDs", child.txIDs)
		}
	}
}

// markPostedAndRelease records the posted txids and re-queues any children that
// were waiting on them.
func (bb *BackgroundBroadcaster) markPostedAndRelease(txIDs []string) {
	now := time.Now()

	bb.depMu.Lock()
	var released []broadcastItem
	for _, txID := range txIDs {
		bb.posted.add(txID, now)
		if children, ok := bb.waiting[txID]; ok {
			released = append(released, children...)
			delete(bb.waiting, txID)
		}
	}
	bb.depMu.Unlock()

	bb.requeue(released)
}

// requeue hands released items to the requeue dispatcher. It neither
// blocks (a full broadcast channel would otherwise deadlock the very workers
// meant to drain it) nor touches bb.wg: growing the WaitGroup from a worker races
// with Stop's Wait ("WaitGroup misuse: Add called concurrently with Wait"), so
// the only requeue goroutine is the long-lived one Start creates.
func (bb *BackgroundBroadcaster) requeue(items []broadcastItem) {
	if len(items) == 0 {
		return
	}

	bb.requeueMu.Lock()
	bb.requeueQueue = append(bb.requeueQueue, items...)
	bb.requeueMu.Unlock()

	select {
	case bb.requeueWake <- struct{}{}:
	default: // a wake-up is already pending and drains everything queued by then
	}
}

// requeueDispatcher puts requeued items back on the broadcast channel.
func (bb *BackgroundBroadcaster) requeueDispatcher() {
	defer bb.wg.Done()
	for {
		select {
		case <-bb.ctx.Done():
			return
		case <-bb.requeueWake:
			if !bb.drainRequeue() {
				return
			}
		}
	}
}

// drainRequeue moves everything queued so far onto the broadcast channel,
// reporting false if the broadcaster is shutting down.
func (bb *BackgroundBroadcaster) drainRequeue() bool {
	for {
		bb.requeueMu.Lock()
		batch := bb.requeueQueue
		bb.requeueQueue = nil
		bb.requeueMu.Unlock()

		if len(batch) == 0 {
			return true
		}
		for _, item := range batch {
			select {
			case bb.broadcastChannel <- item:
			case <-bb.ctx.Done():
				return false
			}
		}
	}
}

// parentWaitSweeper settles children whose parent wait has run out so a
// never-posted parent cannot hold them forever, and prunes the remembered txids
// so they cannot grow with lifetime transaction volume.
func (bb *BackgroundBroadcaster) parentWaitSweeper() {
	defer bb.wg.Done()
	ticker := time.NewTicker(bb.sizing.sweepInterval())
	defer ticker.Stop()
	for {
		select {
		case <-bb.ctx.Done():
			return
		case <-ticker.C:
			bb.sweep(time.Now())
		}
	}
}

func (bb *BackgroundBroadcaster) sweep(now time.Time) {
	bb.depMu.Lock()
	expired := bb.takeExpiredLocked(now)
	cutoff := now.Add(-bb.sizing.postedRetention())
	bb.enqueued.prune(cutoff)
	bb.posted.prune(cutoff)
	bb.depMu.Unlock()

	if len(expired) == 0 {
		return
	}

	// A parent may have reached the network by another path while its children
	// waited; ask the database once more before giving up on posting them here.
	bb.recordParentsAlreadyOut(slices.Collect(maps.Keys(expired)))

	var released []broadcastItem
	bb.depMu.Lock()
	for parentID, children := range expired {
		if bb.posted.has(parentID) {
			released = append(released, children...)
			delete(expired, parentID)
		}
	}
	bb.forgetLocked(expired)
	bb.depMu.Unlock()

	bb.requeue(released)
	bb.logDeferred(expired, "parent wait ran out")
}

// takeExpiredLocked removes and returns, by parent, the parked items whose
// parent wait has run out. Children of a parent that this pool still holds do not
// expire: that parent is either posted or handed to the cron, and both settle its
// children. However long it queues, behind a rate limit for instance, the cron would
// not send them any sooner. An unknown parent still waiting to be sent has most likely
// overflowed to the send_waiting cron, and its children follow it there after the short
// UnknownParentWait grace. The grace covers a parent enqueued moments after its child,
// which is the race this gating exists for. Caller must hold depMu.
func (bb *BackgroundBroadcaster) takeExpiredLocked(now time.Time) map[string][]broadcastItem {
	expired := make(map[string][]broadcastItem)
	bb.parked = 0
	for parent, children := range bb.waiting {
		if bb.enqueued.has(parent) {
			bb.parked += len(children)
			continue
		}
		kept := children[:0]
		for _, item := range children {
			if now.Sub(item.parkedAt) > bb.sizing.unknownParentWait() {
				expired[parent] = append(expired[parent], item)
				continue
			}
			kept = append(kept, item)
		}
		bb.parked += len(kept)
		if len(kept) == 0 {
			delete(bb.waiting, parent)
		} else {
			bb.waiting[parent] = kept
		}
	}
	return expired
}

// broadcast posts the item and publishes the outcome of each of its transactions, except for
// the ones kept back by the broadcaster's rate limit, which have none yet. It returns those,
// and the ones that did not go out because no broadcaster could be reached.
func (bb *BackgroundBroadcaster) broadcast(ctx context.Context, item *broadcastItem) (rateLimited, failed []string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("recovered from panic during broadcast: %v", r)
		}
	}()

	results, err := bb.broadcastHandler.BackgroundBroadcast(ctx, item.beef, item.txIDs)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to broadcast beef: %w", err)
	}

	for _, res := range results {
		if res.RateLimited() {
			rateLimited = append(rateLimited, res.TxID.String())
			continue
		}
		if res.Status == wdk.ReviewActionResultStatusServiceError {
			failed = append(failed, res.TxID.String())
		}
		if bb.txBroadcastedEvents == nil {
			continue
		}

		msg := wdk.CurrentTxStatus{
			TxID:      res.TxID.String(),
			Status:    res.Status.ToStandardizedStatus(),
			Reference: res.Reference,
			Labels:    res.Labels,
		}

		if len(res.Errors) > 0 {
			broadcastError := &wdk.CurrentTxError{
				CompetingTxs: res.CompetingTxs,
				Errors:       map[string]error(res.Errors),
			}
			msg.Error = broadcastError
		}

		bb.txBroadcastedEvents.Publish(msg)
	}

	return rateLimited, failed, nil
}
