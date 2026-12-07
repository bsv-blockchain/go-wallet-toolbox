# Storage backend boundary and Aerospike prototype

The goal is to find out whether an Aerospike backend can improve committed wallet write throughput while preserving wallet behavior, durability, and recovery. The first milestone is a shared create, process, and broadcast benchmark backed by real Postgres and Aerospike servers. A full Aerospike provider, data migration, and deployment are later decisions.

## What the current interface supports

| Boundary | What it supports today | Work needed |
| --- | --- | --- |
| [Wallet action interfaces](../../../pkg/wallet/internal/actions/interfaces.go) | Wallet flows can depend on small interfaces for create, process, and abort. | Keep these signatures and wallet behavior stable. |
| [`wdk.WalletStorageProvider`](../../../pkg/wdk/storage.interface.go) | The [manager](../../../pkg/storage/storage_manager.go) and [server](../../../pkg/storage/server.go) can take another provider. The contract also includes migration, activation, sync, and table-shaped reads. | Use this as the compatibility boundary for a complete provider. Document required behavior before wiring a second provider into the server. |
| [Storage actions and repositories](../../../pkg/storage/internal/actions/repos.interface.go) | Several actions use repository interfaces and a unit of work. Create and funding still use GORM transactions directly, and some repository signatures expose persistence models. | Extract the atomic funding and write operations used by the prototype. Keep engine types inside each backend. |
| [Server and monitor wiring](../../../pkg/infra/server.go) | Infra constructs the GORM provider, and the monitor takes a GORM connection for its lock. | When adding production wiring, inject a backend-specific provider and a monitor lock through separate dependencies. Preserve coordination across service instances. |

The V1 client illustrates why compiling against the provider interface is insufficient. Some methods return unimplemented errors and two filtered reads return empty results. A complete second provider needs tests that compare observable behavior, including result and error semantics. [V1 client](../../../pkg/storage/client.go) · [Current adapter conformance test](../../../pkg/storage/adapter_conformance_test.go)

## Baseline and performance hypotheses

The local Docker experiment used Postgres 18.7 and 512 actions with eight producers. The existing benchmark starts with one mined input per action, uses an in-process blockchain service fixture, and waits for background broadcast writes to finish. Elapsed time per action is a throughput measure. Foreground p95 measures the caller's latency.

| Postgres experiment | Elapsed per action | Postgres execution per action |
| --- | ---: | ---: |
| Fresh schema before `ANALYZE` | 6.90 ms | 21.41 ms |
| After `ANALYZE`, default driver settings | 4.52 ms | 1.73 ms |
| After `ANALYZE`, pgx extended protocol | 3.35 ms | 1.49 ms |
| After `ANALYZE`, asynchronous commit diagnostic | 2.48 ms | 1.49 ms |

Before `ANALYZE`, three change-output statements used about 89% of reported SQL execution time. One captured plan estimated one output row, read 256, and repeated the transaction lookup for each. The write path issued about 67 SQL statements, including eight commits, per action across the benchmark. A separate BEEF benchmark went from one query and 55 µs for a mined root to 17 queries and 1.03 ms at unproven depth 16.

These are individual local results. The Tokenovate application profiles show significant database client work, but they have no matching Postgres server capture. Rerun the baseline before comparing backends and use synchronous durability for the main comparison. The asynchronous commit experiment measures sensitivity to acknowledgement timing. [Postgres runbook](../../testing-postgres.md#storage-benchmarks-and-profiles) · [Benchmark source](../../../pkg/storage/provider_postgres_bench_test.go)

## Phase 1. Establish the behavior contract

- [ ] Trace the current behavior of `CreateAction`, `ProcessAction`, `AbortAction`, delayed broadcast, and the external status updates relevant to the prototype. Record their durable state changes, which effects happen after commit, and what callers see on retry.
- [ ] Create a backend-neutral fixture that seeds wallets and UTXOs and checks results and invariants. Reuse the existing Postgres tests for concurrent claims on a supplied outpoint and on a shared funding pool. Keep SQL assertions where they establish a Postgres-specific property. Share assertions about wallet state and observable outcomes across engines. [Supplied outpoint contention](../../../pkg/storage/internal/integrationtests/concurrency_create_action_test.go) · [Shared pool contention](../../../pkg/storage/internal/integrationtests/concurrency_change_funding_test.go)
- [ ] Cover automatic and supplied inputs, several inputs per action, exhausted pools, concurrent claims, release on abort, rollback after a partial write, and retry after a known failure or ambiguous commit. Validate that a late or duplicate broadcast result preserves a newer status and cannot resurrect spent change. Include the race between abort and broadcast claim.
- [ ] Verify that a committed action and its reservations become visible together, and that processing preserves transaction, output, and UTXO state across failures and restarts. Exercise tenant isolation with two wallets and shared transaction IDs where applicable.

**Exit criterion.** The shared tests pass on the existing Postgres implementation and fail when the fixture deliberately violates a reservation or state-transition invariant.

## Phase 2. Extract the minimum write boundary on Postgres

- [ ] Define an internal operation for funding and persisting a new action atomically. Keep wallet validation, fee policy, and response assembly in shared Go code wherever practical. Put candidate selection, reservation checks, durable writes, and engine-specific conflict handling behind the operation. Preserve existing fee, priority input, change, and retry behavior. [Create transaction scope](../../../pkg/storage/internal/actions/create.go#L449) · [Reservation guard](../../../pkg/internal/storage/repo/transactions.go#L129)
- [ ] Use the same approach for the delayed path where the prototype needs it. Define the atomic state changes for queueing, claiming work before a post, and applying the post result. Keep the external broadcast call outside database transactions. Preserve idempotency and the existing guards for late results and spent outputs. [Queueing and broadcast](../../../pkg/storage/internal/actions/process.go)
- [ ] Implement the boundary with the current Postgres repositories first. Keep the public provider interface and SQL backends compatible. Validate SQLite correctness for shared code and rerun the Postgres benchmark to measure the cost of the refactor.
- [ ] Establish a tuned Postgres comparator. Verify change-output query plans with realistic table statistics and row counts, repeat the pgx extended-protocol experiment under the deployment's connection setup, and measure a single-transaction queue operation independently. Record each change so the comparison uses a known baseline and can attribute gains.

**Exit criterion.** The committed write workload runs through a backend-neutral boundary. The Postgres behavior suite passes, and its baseline and tuned results are reproducible.

## Phase 3. Build the Aerospike write prototype

Aerospike Database 8 and the Go v8 client support multi-record transactions within one strong-consistency namespace. Strong consistency is available in Enterprise Edition and Aerospike Cloud Managed Service. Aerospike supports keyed and batch commands within a transaction. Its transaction architecture lists queries as unsupported transaction commands. That distinction shapes how funding candidates can be found and claimed. [Database transactions](https://aerospike.com/docs/database/learn/transactions/) · [Transaction architecture](https://aerospike.com/docs/database/learn/architecture/transactions/) · [Go client](https://aerospike.com/docs/develop/client/go/) · [Strong consistency](https://aerospike.com/docs/database/learn/strong-consistency/)

- [ ] Define record keys for the wallet identity, action reference, known transaction, output, and UTXO claim. Specify which records are shared across wallets and which are keyed by tenant. Decide how the prototype maps these keys to stable public identifiers and outpoints.
- [ ] Prototype keyed funding buckets or another explicit access path for bounded candidate discovery. Partition by wallet, basket, and spend tier, with enough granularity to avoid funneling one wallet's writes through a single record. Measure single-wallet contention before choosing a partitioning scheme.
- [ ] Recheck a candidate's current owner, eligibility, and reservation state inside the transaction. Candidate discovery outside the transaction can become stale. Retry discovery on a conflict and verify that candidate ordering, exclusions, and the insufficient-funds result match the wallet's behavior under contention. Put the claim, action record, and required index changes in the same transaction.
- [ ] Implement the committed process and delayed-broadcast lifecycle for the same test workload. Handle an ambiguous commit by reconciling the durable outcome with a stable operation identity before retrying. Verify restart recovery of queued actions and preservation of the pre-broadcast claim guard.
- [ ] Record replication, acknowledgement, and persistence settings. Exercise the prototype on a real strong-consistency cluster, including a process restart and a node or network failure. A single-node run can validate basic behavior and local latency. It supplies limited evidence about failover and distributed performance.

**Exit criterion.** The prototype passes the shared write, contention, rollback, and recovery tests on real Aerospike. It can run the same foreground and background workload as Postgres.

## Phase 4. Compare and decide

- [ ] Run both engines with the same dataset, wallet count, action mix, concurrency, proof depth, and broadcast fixture. Include one hot wallet and many independent wallets, mined and unproven change, and both small and production-sized datasets. Report steady-state runs separately from bootstrap runs.
- [ ] Compare committed actions per second, foreground p50/p95/p99, background completion and drain time, client and server CPU, allocations, round trips, conflicts, retries, and time spent waiting for commits. Record error counts and verify that each measured action completed the intended path. Repeat sufficiently to report spread and test under equivalent durability settings. [Existing benchmark and profiling workflow](../../testing-postgres.md#storage-benchmarks-and-profiles)
- [ ] Before authorizing a full buildout, demonstrate a repeatable improvement over tuned Postgres on the target workload. Agree on the required margin and latency target before evaluating the comparison. Include operational costs, recovery behavior, and the cost of implementing the remaining provider features.

## Full provider work after the prototype

If the comparison justifies a full backend, design the remaining access patterns explicitly. These include ordered paginated reads and totals, label and tag filtering, certificates, BEEF ancestry and proof hydration, balance, incremental sync with stable cursors, and monitor operations such as reorg and status reconciliation. Verify behavior against Postgres through the wallet manager and supported wire protocols. Specify bootstrap, backup and restore, migration verification, and rollback before transitioning live wallet data. [Provider contract](../../../pkg/wdk/storage.interface.go) · [Sync implementation](../../../pkg/storage/internal/sync/sync_to_writer.go) · [Monitor contract](../../../pkg/monitor/interface.go)

## Implementation available for interface review

The [writer](../../../pkg/internal/storage/actionstore/store.go) takes a callback
which builds an unsigned action using transaction-scoped funding. The wallet
retains fee policy, fallback, change distribution and response assembly. The
backend validates reservations and commits the action, its outputs, and the
input claims together. A callback error discards the attempt. A callback may
run again after a definite contention failure. It must have no external side
effects. [SQL implementation](../../../pkg/internal/storage/actionstore/sql.go) · [Candidate operations](../../../pkg/internal/storage/funder/sql.go)

The [Aerospike prototype](../../../pkg/internal/storage/actionstore/aerospike/store.go)
stores wallet-scoped action references and numeric output IDs. Signing adds a
wallet-scoped outpoint lookup. A shared known-transaction record holds the raw
bytes and posting state. A durable sharded queue supports worker restart.
Each funding shard holds an ordered map keyed by amount and output ID. Bounded
range reads discover candidates, and the write transaction rechecks the owner,
tier, value and spent marker. A successful build removes the claimed entries
from the index in that transaction. A commit error triggers reconciliation on
the original transaction identity. An unresolved outcome is reported to the
caller. Cross-request idempotency after a lost create response still needs a
publicly supplied operation identity.

SQL preserves two commit points for a new delayed action. SpendTransaction
stores the signed bytes and an unsent known transaction, which the waiting
monitor can already recover. After verification, QueueDelayedBroadcast
advances eligible wallet transactions and indexes unspent change together. The queue operation returns the
observed status if another writer won. A worker takes its post claim after
commit. The prototype implements unsigned abort and the delayed successful
broadcast workload. The public wallet provider still uses SQL. Failure-result
and monitor reconciliation, public read APIs, history parity, and deployment
wiring remain outside the prototype. [SQL queue](../../../pkg/internal/storage/repo/known_tx.go) · [Prototype lifecycle](../../../pkg/internal/storage/actionstore/aerospike/lifecycle.go)

The [shared contract](../../../pkg/internal/storage/actionstore/contract_test.go)
checks rollback, multi-input selection, exhausted pools and tenant isolation.
The [comparison benchmark](../../../pkg/internal/storage/actionstore/benchmark_test.go)
and [container recovery test](../../../pkg/internal/storage/actionstore/aerospike_test.go)
are available. Acceptance of a second backend still requires measurements on
both real engines and a recovery run with more than one node. [Run commands](../../testing-postgres.md#comparing-committed-writes-with-the-aerospike-prototype)
