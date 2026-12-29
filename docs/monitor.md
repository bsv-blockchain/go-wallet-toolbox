## MONITOR: BSV Wallet Toolbox API Documentation

The documentation is split into various pages; this page covers the Monitor and related API.

To function properly, a wallet must be able to perform a number of housekeeping tasks:

- Ensure transactions are sent to the network without slowing application flow or when created while offline.
- Obtain and merge proofs when transactions are mined.
- Detect and propagate transactions that fail due to double-spend, reorgs, or other reasons.

These tasks are the responsibility of the Monitor.

### Quick start

```go
package main

import (
    "context"
    "log/slog"
    "os"
    "time"

    "github.com/bsv-blockchain/go-wallet-toolbox/pkg/monitor"
    "github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
)

// Minimal in-memory storage demonstrating the required interface.
type memoryStorage struct{}

func (memoryStorage) SynchronizeTransactionStatuses(ctx context.Context) error { return nil }
func (memoryStorage) SendWaitingTransactions(ctx context.Context, minTransactionAge time.Duration) error { return nil }
func (memoryStorage) AbortAbandoned(ctx context.Context) error { return nil }
func (memoryStorage) UnFail(ctx context.Context) error { return nil }

func main() {
    logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
    storage := memoryStorage{}

    daemon, err := monitor.NewDaemon(logger, storage)
    if err != nil { panic(err) }

    cfg := defs.DefaultMonitorConfig()
    if err := daemon.Start(cfg.Tasks.EnabledTasks()); err != nil { panic(err) }

    // Keep running to allow scheduled tasks to execute.
    select {}
}
```

### Event channels

The daemon (and the storage background broadcaster, via `storage.WithBackgroundBroadcasterChannel`) publish transaction updates on the channels the caller passes in. Events are never dropped: whatever a channel cannot take yet is buffered in memory and delivered in order. Components given the same channel share one ordered queue.

| Channel (option) | Status | Published when |
|---|---|---|
| `WithBroadcastedTxChannel` | `waiting` | a delayed-broadcast tx is queued |
| | `broadcasted` | the POST is accepted, or the Arcade SSE stream moves the tx out of `unsent`/`sending` first (exactly one of the two reports it) |
| | `doubleSpend`, `invalidTx`, `serviceError` | the POST is rejected or fails |
| `WithProvenTxChannel` | `mined` | a proof arrives over SSE or `check_for_proofs` finds one |
| | `doubleSpend`, `invalidTx`, `waiting` | SSE REJECTED is confirmed, or is requeued for rebroadcast; `check_for_proofs` finds a changed state |
| `WithBroadcasterStatusChannel` | `received`, `sentToNetwork`, `acceptedByNetwork`, `seenOnNetwork`, `seenMultipleNodes`, `stumpProcessing`, `mined`, `immutable`, `invalidTx`, `doubleSpend`, `pendingRetry`, `unknown` | every SSE event for a tx known to the storage, whether or not it changed the stored state. Needs `WithBroadcastEventStream`. |

All three channels carry `wdk.CurrentTxStatus`, so one channel can be passed to all of them: the events then arrive in a single order and the reader filters by `Status`. On the broadcaster status channel the Arcade status is mapped by `BroadcastStatusEvent.StandardizedStatus` (`MINED` → `mined`, `REJECTED` → `invalidTx`, `DOUBLE_SPEND_ATTEMPTED` → `doubleSpend`, …; an unrecognized one → `unknown`). On this channel `invalidTx` and `doubleSpend` are what Arcade reported; the storage re-checks them, and the confirmed outcome comes on the proven channel. The event carries the block hash and height, the merkle path when Arcade sends one, and Arcade's extra info and competing txs in `Error`. The events of one tx are published in stream order.

`broadcasted` comes from whichever path moves the tx first, so a host that wants it must pass the same channel to both `storage.WithBackgroundBroadcasterChannel` and `monitor.WithBroadcastedTxChannel`. A host that wires only the storage option misses `broadcasted` whenever the SSE stream gets there first, which with Arcade is most of the time. Before, that event came on the proven channel.

The same status is stored per tx in `known_txs.broadcaster_status`, next to the stored `status`, whether or not anyone subscribes to the channel. `ListTransactions` returns both: `Status` (the wallet's own state: `waiting`, `broadcasted`, `mined`, …) and `BroadcasterStatus` (the latest Arcade status: `seenOnNetwork`, `immutable`, …; empty when none was received). `ListTransactionsArgs` filters on each separately with `Status` and `BroadcasterStatus`. The stored broadcaster status only moves forward along the lifecycle, so a replayed older event does not change it; `unknown` is not stored. It is cleared when the tx is requeued for rebroadcast or its block is reorged out. The column is local to this storage and is not synced.

`infra.Server` does not expose the broadcaster status channel in its configuration; to use it, set up the monitor yourself.

### Several instances on one database

`NewDaemonWithGORMLocker` lets several instances of one wallet share a database: the monitor work that must not be done twice runs on one instance at a time, decided by leases in the `bsv_monitor_job_locks` table (one row per job; an instance holds a job while its row names it and the lease has not run out).

- **Scheduled tasks** (`check_for_proofs`, `send_waiting`, `fail_abandoned`, `un_fail`): every instance schedules each task on its own timer, and the first one to tick takes the lease. After the run the lease is kept until just after that instance's next tick (one interval after the run started, plus a tenth of the interval, at most 5 s), so the other instances skip their ticks and the task runs once per interval across all instances. The owner keeps the task for as long as it runs. If it stops ticking (it crashed), the lease runs out that long after its last run started, or, while a run is still going, `max(2 × interval, 5m)` after it started, and the next instance to tick takes the task.
- **Broadcaster stream** (`WithBroadcastEventStream`): every instance would receive every event of the wallet's Arcade SSE stream, so only the instance holding the `monitor_stream_broadcast_events` lease consumes it. It renews the lease every 10 s; the lease lasts 30 s. The other instances try to take it every 10 s, so after a crash another instance resumes the stream within about 40 s, from the replay cursor in the key-value store (replayed events are applied again harmlessly). The events the stream causes (every broadcaster status event, and the `broadcasted`, `mined`, … updates it applies) are therefore published only by that instance, and events from scheduled tasks only by the instance that ran the task; a host that wants all of them must collect events from every instance, not from one.
- **`Stop`** releases the instance's leases, so after a planned shutdown the other instances take the tasks and the stream over on their next tick or try. If a task is still running when `Stop` gives up waiting for it (after 10 s), the task leases are kept and run out on their own, so no other instance runs that task at the same time.
- **Restart after a crash**: an instance that did not call `Stop` leaves its leases behind, and the restarted process is a new owner, also when it is the only instance. Until they run out it skips the tasks, including a `StartImmediately` run (which then happens on a later tick), and does not consume the stream.
- **Clocks**: each instance compares the leases with its own clock, so keep the clocks synchronized (NTP). A skew beyond the lease margin (a tenth of the interval, at most 5 s) can make a task run more than once per interval.
- **Reorg and new-tip events** are handled by every instance that subscribes to them: both updates are idempotent and happen once per block (see [Reorg handling](#reorg-handling)).

A daemon built with `NewDaemon` and no locker runs every task and consumes the stream itself, as a single instance.

### SynchronizeTransactionStatuses
- Reconciles locally stored transaction records with the latest on-chain state.
- Updates statuses (for example, pending → confirmed/failed) and stores proofs when available.
- Ensures the wallet’s view of each transaction matches the network.

```go
// One-off (assumes you have ctx and a storage implementing MonitoredStorage)
if err := storage.SynchronizeTransactionStatuses(ctx); err != nil {
    // handle error
}

// Schedule only this task (assumes you created daemon)
_ = daemon.Start(map[defs.MonitorTask]defs.TaskConfig{
    defs.CheckForProofsMonitorTask: {
        Enabled:          true,
        IntervalSeconds:  60,    // run every 60s
        StartImmediately: true,
    },
})
```

### SendWaitingTransactions
- Broadcasts transactions that are queued in a “waiting” state.
- Respects a minimum age threshold so very new items can settle before send attempts.
- On the first run, sends all waiting transactions; on subsequent runs, sends only those older than the threshold.

```go
// One-off with minimum age (requires import of time)
if err := storage.SendWaitingTransactions(ctx, 5*time.Minute); err != nil {
    // handle error
}

// Schedule only this task
_ = daemon.Start(map[defs.MonitorTask]defs.TaskConfig{
    defs.SendWaitingMonitorTask: {
        Enabled:          true,
        IntervalSeconds:  300,   // 5 minutes
        StartImmediately: true,  // send immediately on startup
    },
})
```

### AbortAbandoned
- Marks transactions as failed when they appear abandoned (stuck or no longer progressing).
- Frees up workflows and resources so these items can be retried or handled explicitly.
- Helps prevent indefinite “in-flight” states.

```go
// One-off
if err := storage.AbortAbandoned(ctx); err != nil {
    // handle error
}

// Schedule only this task
_ = daemon.Start(map[defs.MonitorTask]defs.TaskConfig{
    defs.FailAbandonedMonitorTask: {
        Enabled:         true,
        IntervalSeconds: 300, // 5 minutes
    },
})
```

### UnFail
- Rechecks transactions previously marked as failed to see if they actually succeeded later.
- If confirmation is detected, clears the failure and updates to the accurate status/proof.
- Corrects false negatives from transient errors or external broadcasts.

```go
// One-off
if err := storage.UnFail(ctx); err != nil {
    // handle error
}

// Schedule only this task
_ = daemon.Start(map[defs.MonitorTask]defs.TaskConfig{
    defs.UnFailMonitorTask: {
        Enabled:         true,
        IntervalSeconds: 600, // 10 minutes
    },
})
```

### Reorg handling
When chaintracks is enabled, the monitor subscribes to reorg events. Each event lists the hashes of the blocks that are no longer on the main chain. Both modes start the same way:

1. `HandleReorg` clears the merkle proof (path, root, height, block hash) of every known transaction proven in an orphaned block.
2. Each of those transactions is set to status `reorg` and gets a `reorgInvalidatedProof` history note.
3. Until a new proof is stored, BEEFs that include such a transaction carry its raw transaction and ancestors instead of a stale proof, so recipients can still verify them.

The state lives in the database, so it survives restarts. With several storage-server instances, each one receives the event; the update is keyed on the orphaned block hash, so running it more than once changes nothing.

`monitor.reorg.mode` only decides **when** the new proof is fetched:

- **`immediate` (default)**: the `check_for_proofs` task (`SynchronizeTransactionStatuses`) re-proves the transactions on its next run, like any other unproven transaction.
- **`delayed`**: `check_for_proofs` skips them until `age_seconds` have passed since their proof was cleared. This avoids fetching proofs while the chain tip may still be unstable. After that, re-proving and retries follow the usual `synchronize_tx_statuses` rules (`max_attempts`, `blocks_delay`).

```yaml
monitor:
  reorg:
    mode: delayed     # immediate | delayed
    age_seconds: 600  # how long after the reorg to start re-proving
```

`synchronize_tx_statuses.blocks_delay` adds a separate, block-based safeguard in both modes: a proof is accepted only once the transaction has at least that many confirmations.

### Where proofs come from

With Arcade enabled, merkle proofs arrive on the Arcade SSE stream (`MINED` events). A chaintracks new-tip event only records the block and the local time it was first seen; it does not poll anything. The `check_for_proofs` task also records the tip it reads, so counting works without chaintracks.

With Arcade, `check_for_proofs` polls the merkle path itself only for transactions still unproven after `synchronize_tx_statuses.proof_check_after_blocks` (default 2) blocks were first seen after the transaction was broadcast. The wallet keeps the newest `proof_check_after_blocks` blocks in the key-value store; a transaction is overdue when it was broadcast before the oldest of them was seen. Transactions this wallet never posted itself (e.g. internalized ones) are overdue at once, since no SSE proof will come for them. A requeue for rebroadcast and a reorg restart the wait. `0` polls every unproven transaction on each run.

The wait applies only when Arcade is enabled **and** has a `callback_token`: without a token, broadcasts carry no `X-CallbackToken` and the SSE stream is not scoped to this wallet, so no proof would arrive. It also assumes the monitor consumes the stream (`monitor.WithBroadcastEventStream`); the infra server wires it. A library user who enables Arcade with a token but does not wire the stream into the monitor should set `proof_check_after_blocks: 0`, or proofs arrive about a block later than they could.

Before it stores a polled proof, `check_for_proofs` computes the merkle root from the proof and checks it against the main chain at the proof's height (`IsValidRootForHeight`, the same check the SSE path makes for a path carried in a `MINED` event). The stored height and root are the ones checked; a provider whose block header height differs from the merkle path's is treated as a failed check. All transactions of a block share one root, so a run asks about each block once; the answer is kept only for that run, since "not on the main chain" can also mean a chain tracker that has not seen the block yet.

A provider may keep reporting a proof from a block that lost a reorg. Such a proof is ignored and counts as a failed attempt, so the transaction is requeued for rebroadcast once it runs out of attempts instead of being marked mined. It is logged at warn, or at debug when the block is within two blocks of the checked height. If the check itself fails (every chain tracker unreachable), the proof is not stored and the failure also counts as an attempt, like a failed merkle path lookup: a validator outage that lasts `max_attempts` blocks requeues mined transactions for rebroadcast.

Without Arcade (or without a callback token), `proof_check_after_blocks` is not used: there is no SSE proof push, so `check_for_proofs` polls every unproven transaction on each run, as before.

### Backlog: how much one run checks

`check_for_proofs` walks the overdue transactions in **passes**, oldest first (by creation time, then txid). One run checks at most `synchronize_tx_statuses.max_txs_per_run` (default 1000) of them and fetches their merkle paths 16 at a time. A run has about one task interval (60 s by default) before its context expires, so it stops starting new lookups once 80% of that time is spent, and cuts off any lookup still running at 90%. That leaves the rest for counting attempts, the timeouts and storing the cursor. A cut-off lookup is not counted as an attempt (the timeout was the run's, not the network's): the next run continues from it, and the transactions after it in the run are checked again too, so their attempts are counted then and not twice. If the same transaction is the first candidate and is cut off in 3 runs in a row (a provider slower than the run's budget), its lookup counts as a failed attempt on the third run and the pass moves past it; otherwise the pass would never move and the transaction would never be requeued. The count is kept in the key-value store (`synchronize_tx_statuses_stalled_candidate`) and starts over once a run gets past it.

The candidate query reads each status in `(created_at, tx_id)` order, at most one page of it, and merges the results, so a page does not read the whole backlog. That order comes from the index `idx_known_txes_status_created_at_tx_id` on `known_txes`. Storage migration creates it; on a large existing table on Postgres, building it blocks writes to that table for as long as the build takes.

When a run does not reach the end of the backlog, it stores a cursor (the last transaction it got to) in the key-value store, and the next run, one interval later rather than one block later, continues after it. A run that reaches the end closes the pass and marks the block as checked; the next pass starts on the next block.

Each transaction is therefore checked once per pass and never more than once per block, however large the backlog:

- `max_attempts` keeps counting blocks, not runs, so a backlog does not shorten the time before a transaction is requeued for rebroadcast;
- old transactions that never get a proof cannot hold back younger ones, since a pass moves past them.

A transaction requeued or reorged during a pass keeps its position and is picked up by the next pass. The cursor survives restarts; a run that fails keeps it where it was. `wallet.proofs.overdue_txs` reports the transactions taken by the last run (at most `max_txs_per_run`), not the whole backlog.

**Behaviour change (without Arcade).** A new chaintracks tip no longer starts a proof check, so `check_for_proofs` is the only source of proofs without Arcade. Do not disable it in that setup; the server logs a warning at startup if both Arcade and `check_for_proofs` are off. A proof is now picked up on the next `check_for_proofs` run after the block is seen (60 s by default) instead of right on the new-tip event.

Metrics:

| Metric | Type | Meaning |
|---|---|---|
| `wallet.proofs.overdue_txs` | gauge | Overdue transactions found in the last `check_for_proofs` run |
| `wallet.proofs.manual_checks_total` | counter (`result` = `found` \| `not_found` \| `off_main_chain` \| `error`) | Manual merkle-path checks; `off_main_chain` is a proof from a block not on the main chain |
| `wallet.proofs.applied_total` | counter (`source` = `sse` \| `manual`) | Proofs applied, by where they came from |
