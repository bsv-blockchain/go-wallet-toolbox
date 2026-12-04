package storage_test

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type postgresBenchmarkStatement struct {
	QueryID    int64
	Query      string
	Calls      int64
	ExecMillis float64
}

// startPostgresBenchmarkProfile collects measurements around the timed workload
// when STORAGE_BENCH_PROFILE_DIR is set. Use one case and a fixed iteration count.
func startPostgresBenchmarkProfile(b *testing.B, db *gorm.DB) func() {
	b.Helper()
	dir := os.Getenv("STORAGE_BENCH_PROFILE_DIR")
	if dir == "" {
		return func() {}
	}

	require.NoError(b, os.MkdirAll(dir, 0o750)) //nolint:gosec // directory comes from a benchmark env var
	name := strings.ReplaceAll(b.Name(), "/", "-") + fmt.Sprintf("-%dx", b.N)
	profilePath := filepath.Join(dir, name+".cpu.pprof")
	cpuProfile, err := os.Create(profilePath) //nolint:gosec // path comes from a benchmark env var
	require.NoError(b, err)

	before := readPostgresBenchmarkStatements(b, db)
	cpuBefore := readPostgresContainerCPU(b, db)
	require.NoError(b, pprof.StartCPUProfile(cpuProfile))
	start := time.Now()
	finished := false
	return func() {
		b.Helper()
		if finished {
			return
		}
		finished = true
		elapsed := time.Since(start)
		// Capture the container counter before StopCPUProfile, which can wait
		// for the profiler's writer goroutine to flush.
		cpuAfter := readPostgresContainerCPU(b, db)
		pprof.StopCPUProfile()
		require.NoError(b, cpuProfile.Close())
		after := readPostgresBenchmarkStatements(b, db)
		deltas := make([]postgresBenchmarkStatement, 0, len(after))
		var totalCalls int64
		var execMillis float64
		for _, statement := range after {
			previous := before[statement.QueryID]
			statement.Calls -= previous.Calls
			statement.ExecMillis -= previous.ExecMillis
			if statement.Calls > 0 {
				deltas = append(deltas, statement)
				totalCalls += statement.Calls
				execMillis += statement.ExecMillis
			}
		}
		slices.SortFunc(deltas, func(a, b postgresBenchmarkStatement) int {
			if order := cmp.Compare(b.ExecMillis, a.ExecMillis); order != 0 {
				return order
			}
			return cmp.Compare(a.QueryID, b.QueryID)
		})

		var report strings.Builder
		fmt.Fprintf(&report, "elapsed=%s\nstatements=%d\npostgres_exec_ms=%.3f\n", elapsed, totalCalls, execMillis)
		if cpuBefore > 0 && cpuAfter >= cpuBefore {
			cpuMicros := cpuAfter - cpuBefore
			fmt.Fprintf(&report, "postgres_container_cpu_ms=%.3f\n", float64(cpuMicros)/1_000)
			b.ReportMetric(float64(cpuMicros)/float64(b.N), "postgres-cpu-us/op")
		} else {
			report.WriteString("postgres_container_cpu_ms=unavailable\n")
		}
		b.ReportMetric(float64(totalCalls)/float64(b.N), "sql-calls/op")
		b.ReportMetric(execMillis/float64(b.N), "postgres-exec-ms/op")

		for _, statement := range deltas {
			fmt.Fprintf(&report, "\n%.3f ms across %d calls\n%s\n", statement.ExecMillis, statement.Calls, statement.Query)
		}
		require.NoError(b, os.WriteFile(filepath.Join(dir, name+".postgres.txt"), []byte(report.String()), 0o600)) //nolint:gosec // path is under the benchmark env var directory
	}
}

func readPostgresBenchmarkStatements(b *testing.B, db *gorm.DB) map[int64]postgresBenchmarkStatement {
	b.Helper()
	var rows []postgresBenchmarkStatement
	err := db.WithContext(b.Context()).Raw(`
		SELECT queryid AS query_id, query, calls, total_exec_time AS exec_millis
		FROM public.pg_stat_statements
		WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
			AND toplevel
			AND query NOT LIKE '%pg_stat_statements%'
			AND query NOT LIKE '%/sys/fs/cgroup/cpu.stat%'
	`).Scan(&rows).Error
	require.NoError(b, err, "install pg_stat_statements in the benchmark database (see docs/testing-postgres.md)")
	snapshot := make(map[int64]postgresBenchmarkStatement, len(rows))
	for _, row := range rows {
		snapshot[row.QueryID] = row
	}
	return snapshot
}

func readPostgresContainerCPU(b *testing.B, db *gorm.DB) int64 {
	b.Helper()
	var cpuMicros int64
	err := db.WithContext(b.Context()).Raw(`
		SELECT COALESCE(
			substring(pg_read_file('/sys/fs/cgroup/cpu.stat', 0, 4096, true) FROM 'usage_usec ([0-9]+)')::bigint, 0)
	`).Scan(&cpuMicros).Error
	require.NoError(b, err, "container CPU sampling requires a benchmark database superuser")
	return cpuMicros
}
