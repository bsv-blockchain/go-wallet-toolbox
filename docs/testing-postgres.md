## Testing with Postgres

This document explains how to run the wallet storage tests against Postgres locally and describes the test isolation model.

### Local development setup

The repository includes a `docker-compose.yaml` with a Postgres service (`db`). To run tests locally:

1. **Start the Postgres service:**
   ```bash
   docker compose up -d db
   ```

2. **Run storage-related tests in Postgres mode:**
   ```bash
   TEST_DB_MODE=postgres go test -p 1 ./pkg/storage/...
   ```

   The `-p 1` flag runs tests serially (Postgres test isolation does not support parallel execution).

3. **Run all storage, internal storage, and testability tests:**
   ```bash
   TEST_DB_MODE=postgres go test -p 1 ./pkg/internal/storage/... ./pkg/storage/... ./pkg/internal/testabilities/...
   ```

### Configuration

#### Database name override

By default, tests use the Postgres database specified in your connection string. To override the database name:

```bash
TEST_DB_NAME=my_test_db TEST_DB_MODE=postgres go test -p 1 ./pkg/storage/...
```

This is useful when you want to isolate tests to a specific database instance.

#### Connection parameters

Tests expect Postgres to be running on `localhost:5432` with:
- **User:** `postgres`
- **Password:** `postgres`
- **Database:** `postgres` (default, can be overridden with `TEST_DB_NAME`)

The user/password/port match the `db` service in `docker-compose.yaml` and the CI workflow. Note the default database differs: docker-compose provisions a database named `storage` (`POSTGRES_DB=storage`), while tests default to the built-in `postgres` maintenance database — both exist on the compose Postgres, so either works. Use `TEST_DB_NAME=storage` to target the compose-provisioned one explicitly.

### Test isolation

#### Schema-per-test isolation

Each test creates its own isolated Postgres schema for the duration of the test. This approach:

- **Prevents cross-test pollution:** Tests do not see each other's data.
- **Enables parallel-safe testing:** Each schema is unique and independent (though tests currently run serially with `-p 1` to avoid connection pool contention).
- **Automatic cleanup:** When a test completes, its schema is dropped and all connections to that schema are closed.

This isolation strategy is implemented in the fixture code (`pkg/internal/testabilities/dbfixtures`, engine-selected via `testmode`) and requires no explicit teardown in individual tests — the cleanup happens automatically during test shutdown.

### Postgres-only tests

Tests that require Postgres features or cannot run against SQLite should skip gracefully when `TEST_DB_MODE` is unset or set to a non-Postgres value:

```go
func TestSomePostgresFeature(t *testing.T) {
    if _, ok := testmode.GetMode().(*testmode.PostgresMode); !ok {
        t.Skip("postgres-only test; set TEST_DB_MODE=postgres to run (see docs/testing-postgres.md)")
    }
    // Test implementation here
}
```

(`testmode.GetMode()` from `pkg/internal/testabilities/testmode` is the codebase's idiom for this check — see `pkg/storage/internal/integrationtests/concurrency_create_action_test.go` for a real example.)

This ensures:
- Tests pass on CI/dev environments without Postgres.
- Developers can opt into Postgres tests when needed.
- The test suite remains portable across databases.

### Storage benchmarks and profiles

Start an isolated Docker instance with statement statistics enabled. The
benchmarks use real Postgres transactions and an in-process blockchain service
fixture. Run the commands from the repository root.

```bash
docker run --rm --detach --name wallet-storage-bench \
  --publish 127.0.0.1:55432:5432 \
  --env POSTGRES_PASSWORD=postgres --env POSTGRES_DB=wallet_storage_bench \
  postgres:18-alpine -c shared_preload_libraries=pg_stat_statements

# Run this after the server is ready.
docker exec wallet-storage-bench psql -U postgres -d wallet_storage_bench \
  -v ON_ERROR_STOP=1 -c 'CREATE EXTENSION pg_stat_statements'

export TEST_DB_MODE=postgres TEST_DB_PORT=55432 TEST_DB_NAME=wallet_storage_bench
go test ./pkg/storage -run '^$' -bench '^BenchmarkPostgres(Action|BEEF)$' \
  -benchtime=256x -benchmem -count=5
```

`BenchmarkPostgresAction` starts with one mined input per operation. It measures
committed create, sign, and delayed process calls with one or eight producers.
Each wave drains after at most 32 operations. The benchmark reports foreground
p95 separately from the time per operation including the background worker.
The one- and eight-producer cases run `ANALYZE` after seeding and before
timing. `workers_8_without_analyze` shows how the same workload behaves in a
fresh schema before column statistics are collected.
`BenchmarkPostgresBEEF` measures retrieval from a mined root with zero, four, or
sixteen unproven descendants in a single chain. Use the same fixed iteration
count for comparisons so the seed pool sizes match.

Set `STORAGE_BENCH_PROFILE_DIR` to collect an application CPU profile and a
Postgres report over the timed workload. Profile one case per process and
increase the iteration count if the CPU profile has few samples.

```bash
profile_dir="$(mktemp -d)"
STORAGE_BENCH_PROFILE_DIR="$profile_dir" go test ./pkg/storage -run '^$' \
  -bench '^BenchmarkPostgresAction$/^workers_8$' -benchtime=1024x -benchmem

STORAGE_BENCH_PROFILE_DIR="$profile_dir" go test ./pkg/storage -run '^$' \
  -bench '^BenchmarkPostgresBEEF$/^unproven_depth_16$' -benchtime=4096x -benchmem

go build -o "$profile_dir/pprof" cmd/pprof
"$profile_dir/pprof" -top -cum \
  "$profile_dir/BenchmarkPostgresAction-workers_8-1024x.cpu.pprof"
cat "$profile_dir/BenchmarkPostgresAction-workers_8-1024x.postgres.txt"
docker stop wallet-storage-bench
```

The report includes statement counts and execution-time deltas from
`pg_stat_statements`. Execution time includes waits. The container CPU counter
comes from cgroup v2 and includes all processes in the container, so keep it
dedicated to the benchmark. If that counter is unavailable, the report still
contains statement statistics and the application CPU profile.

### CI workflow

Postgres tests run automatically in the repo-local CI workflow: `.github/workflows/postgres-tests.yml`

This workflow is intentionally **not** part of the synced fortress template suite. Fortress workflows (`fortress-*.yml`) are overwritten by [Sync] pull requests from the template repository, so Postgres CI lives in its own separate workflow file to survive template syncs.

The workflow:
- Runs on all pushes to `main`/`master` and on all pull requests.
- Starts a Postgres 17-Alpine service with health checks.
- Runs the storage test suites with `TEST_DB_MODE=postgres`.
- Uses a 30-minute timeout and serial execution (`-p 1`) to ensure reliable isolation.

For details, see `.github/workflows/postgres-tests.yml`.

### Comparing committed writes with the Aerospike prototype

From the same checkout, set the Postgres variables above to the disposable
Docker database. The Aerospike test starts its own Enterprise 8.0 container,
publishes a random loopback port, applies a single-node roster, and proves a
multi-record transaction can commit before starting. If the image needs a
feature key for strong consistency, point `AEROSPIKE_FEATURES_FILE` at a local
file. The fixture mounts it read-only. It removes its container and volumes on
cleanup.

```bash
export TEST_AEROSPIKE=1
go test ./pkg/internal/storage/actionstore/... \
  -run 'Test(SQLFundingContract|AerospikeFundingAndRecovery|WriteWorkload|ResolveCommit)' -v
go test ./pkg/internal/storage/actionstore -run '^$' \
  -bench '^BenchmarkCommittedWrites$' -benchtime=256x -benchmem -count=5
TEST_DB_EXTENDED_PROTOCOL=1 go test ./pkg/internal/storage/actionstore -run '^$' \
  -bench '^BenchmarkCommittedWrites/Postgres/' -benchtime=256x -benchmem -count=5
```

`BenchmarkCommittedWrites` times the same funding, signing, persistent queue,
post claim, and acceptance workload on both adapters. The post fixture compares
the claimed bytes with the signed transaction, and the timer includes draining
the worker pool. Each wallet starts with one mined output per action. Cases use
one or eight wallets and one or eight workers. Results include foreground
p50/p95/p99, total drain time per run, and contention retries per action. An
incomplete operation fails the run. Use fixed iteration counts and record the
image IDs, server CPU, memory limits, dataset size and replication settings
alongside the results. The single-node Aerospike case uses replication factor
one and commit-to-device. The restart test kills that container and restarts it
with its data volume intact.

The comparison covers the storage writes. The existing provider benchmark
also measures BEEF, wallet validation and broadcast service plumbing. Its
absolute times cover a different workload. Distributed failover, production
datasets and proof-heavy reads need separate measurements.
