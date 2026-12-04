package storage_test

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	testvectors "github.com/bsv-blockchain/universal-test-vectors/pkg/testabilities"
	"github.com/go-softwarelab/common/pkg/to"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/assembler"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/fixtures"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/fixtures/testusers"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/dbfixtures"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/testmode"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/testutils"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	storagefixtures "github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/testabilities"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

func requirePostgresBenchmark(b *testing.B) {
	b.Helper()
	if _, ok := testmode.GetMode().(*testmode.PostgresMode); !ok {
		b.Skip("requires TEST_DB_MODE=postgres (see docs/testing-postgres.md)")
	}
}

// BenchmarkPostgresAction measures committed create, sign and delayed process
// calls with the real background broadcaster and an in-process broadcast service.
// Each batch drains before the next begins, so ns/op includes the worker's SQL.
func BenchmarkPostgresAction(b *testing.B) {
	requirePostgresBenchmark(b)
	for _, workers := range []int{1, 8} {
		b.Run(fmt.Sprintf("workers_%d", workers), func(b *testing.B) {
			benchmarkPostgresAction(b, workers, true)
		})
	}
	b.Run("workers_8_without_analyze", func(b *testing.B) {
		benchmarkPostgresAction(b, 8, false)
	})
}

func benchmarkPostgresAction(b *testing.B, workers int, analyze bool) {
	const batchSize = 32
	broadcasted := make(chan wdk.CurrentTxStatus, batchSize)
	given, cleanup := testabilities.GivenWithLogger(b, slog.New(slog.DiscardHandler),
		storage.WithBackgroundBroadcasterChannel(broadcasted))
	defer cleanup()
	provider := given.Provider().GORM()
	user := testusers.Alice
	privateKey := user.PrivateKey(b)
	manager := storage.NewWalletStorageManager(user.IdentityKey(b), slog.New(slog.DiscardHandler), provider)
	_, err := manager.MakeAvailable(b.Context())
	require.NoError(b, err)
	faucet := given.Faucet(provider, user)
	// One fresh mined input per action keeps the measured transactions independent.
	// The payout is greater than the change, so a completed action cannot replace
	// a seed input with a single newly created change output.
	for range b.N {
		faucet.TopUp(100_000, testabilities.WithMinedTopUp())
	}
	var seeded int64
	require.NoError(b, provider.Database.DB.WithContext(b.Context()).Model(&models.UserUTXO{}).
		Where("user_id = ? AND utxo_status = ? AND reserved_by_id IS NULL", user.ID, wdk.UTXOStatusMined).
		Count(&seeded).Error)
	require.EqualValues(b, b.N, seeded)
	if analyze {
		// A migrated schema has no column statistics for the seeded data yet.
		// Collect them outside the timer for the steady-state comparison.
		require.NoError(b, provider.Database.DB.WithContext(b.Context()).
			Exec("ANALYZE bsv_transactions, bsv_outputs, bsv_user_utxos").Error)
	}
	// The fixture serves this confirmation state for every proof request.
	given.Provider().BHS().OnMerkleRootVerifyResponse(1000, "", storagefixtures.BHSMerkleRootConfirmed)

	type actionSample struct {
		txID    string
		elapsed time.Duration
		err     error
	}
	samples := make([]actionSample, b.N)
	foreground := make([]time.Duration, b.N)
	derivers := make([]*sdk.KeyDeriver, workers)
	for i := range derivers {
		derivers[i] = sdk.NewKeyDeriver(privateKey)
	}

	finishProfile := startPostgresBenchmarkProfile(b, provider.Database.DB)
	// Also finish on a fatal benchmark assertion. The returned closure is idempotent.
	defer finishProfile()
	b.ReportAllocs()
	b.ResetTimer()
	for start := 0; start < b.N; start += batchSize {
		end := min(start+batchSize, b.N)
		var group sync.WaitGroup
		for worker := range min(workers, end-start) {
			group.Go(func() {
				for i := start + worker; i < end; i += workers {
					began := time.Now()
					txID, err := runPostgresBenchmarkAction(b.Context(), manager, derivers[worker])
					samples[i] = actionSample{txID: txID, elapsed: time.Since(began), err: err}
				}
			})
		}
		group.Wait()
		for i := start; i < end; i++ {
			if samples[i].err != nil {
				b.Fatalf("action %d: %v", i, samples[i].err)
			}
			foreground[i] = samples[i].elapsed
		}

		// Events are emitted after the worker commits status, UTXOs and attempts.
		// Wait for every expected TXID so queue overflow or a failed post cannot
		// silently turn this into a foreground-only benchmark.
		pending := make(map[string]struct{}, end-start)
		for _, sample := range samples[start:end] {
			pending[sample.txID] = struct{}{}
		}
		if len(pending) != end-start {
			b.Fatal("duplicate action TXID")
		}
		timeout := time.NewTimer(15 * time.Second)
		for len(pending) != 0 {
			select {
			case event := <-broadcasted:
				if _, ok := pending[event.TxID]; !ok || event.Error != nil || event.Status != wdk.ReviewActionResultStatusSuccess.ToStandardizedStatus() {
					b.Fatalf("unexpected background result: %+v", event)
				}
				delete(pending, event.TxID)
			case <-timeout.C:
				b.Fatalf("background broadcast did not commit for %d actions", len(pending))
			}
		}
		timeout.Stop()
	}
	b.StopTimer()
	finishProfile()
	slices.Sort(foreground)
	b.ReportMetric(float64(foreground[(len(foreground)*95+99)/100-1])/float64(time.Millisecond), "foreground-p95-ms")
}

func runPostgresBenchmarkAction(ctx context.Context, manager *storage.WalletStorageManager, deriver *sdk.KeyDeriver) (string, error) {
	args := fixtures.DefaultValidCreateActionArgs(func(args *wdk.ValidCreateActionArgs) {
		args.Outputs[0].Satoshis = 60_000
		args.IsDelayed = true
		args.Options.AcceptDelayedBroadcast = to.Ptr(primitives.BooleanDefaultTrue(true))
	})
	created, err := manager.CreateAction(ctx, args)
	if err != nil {
		return "", fmt.Errorf("create: %w", err)
	}
	if len(created.Inputs) != 1 || created.Inputs[0].SourceSatoshis != 100_000 {
		return "", fmt.Errorf("expected one 100000-satoshi input, got %v", created.Inputs)
	}
	signed, err := assembler.NewCreateActionTransactionAssembler(deriver, nil, created).Assemble()
	if err != nil {
		return "", fmt.Errorf("assemble: %w", err)
	}
	if signErr := signed.Sign(); signErr != nil {
		return "", fmt.Errorf("sign: %w", signErr)
	}
	txID := signed.Transaction.TxID().String()
	result, err := manager.ProcessAction(ctx, wdk.ProcessActionArgs{
		IsNewTx:   true,
		IsDelayed: true,
		Reference: to.Ptr(created.Reference),
		TxID:      to.Ptr(primitives.TXIDHexString(txID)),
		RawTx:     signed.Bytes(),
	})
	if err != nil {
		return "", fmt.Errorf("process: %w", err)
	}
	if len(result.SendWithResults) != 1 || result.SendWithResults[0].Status != wdk.SendWithResultStatusSending {
		return "", fmt.Errorf("expected one queued broadcast, got %+v", result)
	}
	return txID, nil
}

// BenchmarkPostgresBEEF covers the repository method called during funding and
// broadcast, with each chain rooted in a stored mined transaction.
func BenchmarkPostgresBEEF(b *testing.B) {
	requirePostgresBenchmark(b)
	for _, depth := range []int{0, 4, 16} {
		b.Run(fmt.Sprintf("unproven_depth_%d", depth), func(b *testing.B) {
			db, cleanup := dbfixtures.TestDatabaseWithLogger(b, slog.New(slog.DiscardHandler))
			defer cleanup()
			rows := postgresBenchmarkAncestry(b, depth)
			require.NoError(b, db.DB.WithContext(b.Context()).Create(&rows).Error)
			tipID := rows[len(rows)-1].TxID
			repo := db.CreateRepositories().KnownTx
			txIDs := []string{tipID}
			preflight, err := repo.GetBEEFForTxIDs(b.Context(), slices.Values(txIDs))
			require.NoError(b, err)
			for _, row := range rows {
				require.NotNil(b, preflight.FindTransaction(row.TxID), "missing BEEF ancestor %s", row.TxID)
			}
			finishProfile := startPostgresBenchmarkProfile(b, db.DB)
			defer finishProfile()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, err := repo.GetBEEFForTxIDs(b.Context(), slices.Values(txIDs)); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			finishProfile()
		})
	}
}

func postgresBenchmarkAncestry(b *testing.B, depth int) []models.KnownTx {
	b.Helper()
	parent := testvectors.GivenTX().WithRecipient(testvectors.Alice).WithInput(100_000).WithP2PKHOutput(90_000).TX()
	rootID := parent.TxID().String()
	proof := testutils.MockValidMerklePath(b, rootID, 1000)
	parent.MerklePath = &proof
	emptyBEEF, err := transaction.NewBeefV2().Bytes()
	require.NoError(b, err)
	rows := make([]models.KnownTx, 0, 1+depth)
	rows = append(rows, models.KnownTx{
		TxID: rootID, Status: wdk.ProvenTxStatusCompleted, RawTx: parent.Bytes(),
		InputBeef: emptyBEEF, MerklePath: proof.Bytes(), BlockHeight: &proof.BlockHeight,
	})
	for range depth {
		inputBEEF, err := parent.BEEF()
		require.NoError(b, err)
		child := testvectors.GivenTX().
			WithRecipient(testvectors.Alice).
			WithInputFromUTXO(parent, 0).
			WithP2PKHOutput(parent.Outputs[0].Satoshis - 1).TX()
		rows = append(rows, models.KnownTx{
			TxID: child.TxID().String(), Status: wdk.ProvenTxStatusUnmined,
			RawTx: child.Bytes(), InputBeef: inputBEEF, WasBroadcast: true,
		})
		parent = child
	}
	return rows
}
