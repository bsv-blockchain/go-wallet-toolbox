package actionstore_test

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	as "github.com/bsv-blockchain/aerospike-client-go/v8"
	"github.com/stretchr/testify/require"
)

// Follow the Teranode fixture's lifecycle: disposable server, mapped port,
// client readiness probe and cleanup. This workload also requires a rostered
// strong-consistency namespace for multi-record transactions.
func startAerospike(t testing.TB) (connect func() *as.Client, restart func()) {
	t.Helper()
	if os.Getenv("TEST_AEROSPIKE") != "1" {
		t.Skip("set TEST_AEROSPIKE=1 to start a disposable Docker server")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	docker := func(ctx context.Context, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "docker", args...) //nolint:gosec // arguments are built by this test
		out, err := cmd.Output()
		e := &exec.ExitError{}
		if errors.As(err, &e) {
			t.Fatalf("docker %s: %s", args[0], e.Stderr)
		}
		require.NoError(t, err)
		return strings.TrimSpace(string(out))
	}
	conf, err := filepath.Abs("testdata/aerospike.conf")
	require.NoError(t, err)
	require.FileExists(t, conf)
	args := []string{"run", "--detach", "--publish", "127.0.0.1::3000", "--volume", conf + ":/etc/wallet.conf:ro"}
	if file := os.Getenv("AEROSPIKE_FEATURES_FILE"); file != "" {
		abs, err := filepath.Abs(file)
		require.NoError(t, err)
		args = append(args, "--volume", abs+":/etc/aerospike/features.conf:ro")
	}
	args = append(args, "aerospike/aerospike-server-enterprise:8.0", "--config-file", "/etc/wallet.conf")
	id := docker(ctx, args...)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		docker(ctx, "rm", "-fv", id)
	})
	connect = func() *as.Client {
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		host, portText, err := net.SplitHostPort(docker(ctx, "port", id, "3000/tcp"))
		require.NoError(t, err)
		port, err := strconv.Atoi(portText)
		require.NoError(t, err)
		var client *as.Client
		require.Eventually(t, func() bool {
			p := as.NewClientPolicy()
			p.Timeout = time.Second
			var err as.Error
			client, err = as.NewClientWithPolicy(p, host, port)
			return err == nil
		}, 45*time.Second, 250*time.Millisecond, "Aerospike service did not become ready")
		t.Cleanup(client.Close)
		node := client.GetNodes()[0]
		roster := "roster-set:namespace=test;nodes=" + node.GetName()
		for _, cmd := range []string{roster, "recluster:"} {
			resp, err := node.RequestInfo(nil, cmd)
			require.NoError(t, err)
			require.True(t, strings.EqualFold(resp[cmd], "ok"), "%s returned %q", cmd, resp[cmd])
		}
		key, ae := as.NewKey("test", "wallet_health", "ready")
		require.NoError(t, ae)
		// A successful MRT commit checks edition, namespace, roster and write readiness.
		require.Eventually(t, func() bool {
			tx := as.NewTxn()
			w := as.NewWritePolicy(0, 0)
			w.Txn = tx
			if err := client.Put(w, key, as.BinMap{"ready": 1}); err != nil {
				_, _ = client.Abort(tx)
				return false
			}
			_, err := client.Commit(tx)
			return err == nil
		}, 30*time.Second, 250*time.Millisecond, "SC namespace rejected test transaction")
		return client
	}
	restart = func() {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		docker(ctx, "kill", id)
		docker(ctx, "start", id)
	}
	return connect, restart
}
