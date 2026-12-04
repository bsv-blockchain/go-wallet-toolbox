package actionstore_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	vectors "github.com/bsv-blockchain/universal-test-vectors/pkg/testabilities"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	walletentity "github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/actionstore"
	aero "github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/actionstore/aerospike"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/funder"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/history"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/dbfixtures"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/testmode"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/txutils"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type writeBackend interface {
	actionstore.Writer
	QueueSigned(context.Context, int, string, []byte) (string, error)
	ClaimForBroadcast(context.Context, string) ([]byte, error)
	ApplyAccepted(context.Context, string) error
}

type sqlWorkload struct{ actionstore.SQL }

// Use the same repository operations as ProcessAction, with a deterministic
// successful post. Wallet reads, script verification and BEEF are measured in
// BenchmarkPostgresAction separately.
func (s sqlWorkload) QueueSigned(ctx context.Context, user int, ref string, raw []byte) (string, error) {
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		return "", err
	}
	row, err := s.Repos.FindTransactionByReference(ctx, user, ref)
	if err != nil {
		return "", err
	}
	if row == nil {
		return "", fmt.Errorf("missing action %s", ref)
	}
	id := tx.TxID().String()
	walletStatus, knownStatus := entity.ProcessActionStatuses(&wdk.ProcessActionArgs{IsDelayed: true})
	err = s.Repos.SpendTransaction(ctx, entity.UpdatedTx{UserID: user, TransactionID: row.ID, TxID: id, TxStatus: walletStatus, ReqTxStatus: knownStatus, RawTx: raw, Tx: tx}, history.NewBuilder().ProcessAction(user))
	if err != nil {
		return "", err
	}
	_, err = s.Repos.QueueDelayedBroadcast(ctx, id)
	return id, err
}

func (s sqlWorkload) ClaimForBroadcast(ctx context.Context, id string) ([]byte, error) {
	ids, err := s.Repos.ClaimKnownTxsForBroadcast(ctx, []string{id})
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	return s.Repos.FindKnownTxRawTx(ctx, id)
}

func (s sqlWorkload) ApplyAccepted(ctx context.Context, id string) error {
	applied, err := s.Repos.AdvanceKnownTxToBroadcasted(ctx, id, wdk.ProvenTxReqBeyondBroadcastStageStatuses, nil, true)
	if err != nil {
		return err
	}
	if !applied {
		return fmt.Errorf("acceptance skipped for %s", id)
	}
	return nil
}

type workload struct {
	store   writeBackend
	users   []int
	seeds   map[uint]*transaction.Transaction
	retries *atomic.Int64
	verify  func(context.Context, []post) error
}

func seedTx(i int) *transaction.Transaction {
	return vectors.GivenTX().WithRecipient(vectors.Alice).WithInput(uint64(21000 + i)).WithP2PKHOutput(20000).TX() //nolint:gosec // test index is non-negative
}

func setupSQL(t testing.TB, n, wallets int) workload {
	log := slog.New(slog.DiscardHandler)
	db, cleanup := dbfixtures.TestDatabaseWithLogger(t, log)
	t.Cleanup(cleanup)
	r := db.CreateRepositories()
	w := workload{retries: new(atomic.Int64), store: sqlWorkload{actionstore.SQL{Repos: r, Funder: funder.NewSQL(log, r.UTXOs, feeModel, 1)}}, seeds: make(map[uint]*transaction.Transaction)}
	w.verify = sqlVerifier(r)
	ctx := t.Context()
	for i := range wallets {
		u, err := r.CreateUser(ctx, fmt.Sprintf("user-%d", i), "bench", wdk.DefaultBasketConfiguration())
		require.NoError(t, err)
		w.users = append(w.users, u.ID)
	}
	basket := wdk.BasketNameForChange
	for i := range n {
		tx := seedTx(i)
		id := tx.TxID().String()
		user := w.users[i%wallets]
		require.NoError(t, r.CreateTransaction(ctx, &entity.NewTx{
			UserID: user, Reference: fmt.Sprintf("seed-%d", i), TxID: &id, Status: wdk.TxStatusCompleted, UTXOStatus: wdk.UTXOStatusMined,
			Outputs: []*entity.NewOutput{{Vout: 0, BasketName: &basket, Change: true, Spendable: true, Satoshis: 20000, Type: wdk.OutputTypeP2PKH}},
		}))
		out, err := r.FindOutput(ctx, user, wdk.OutPoint{TxID: id, Vout: 0})
		require.NoError(t, err)
		require.NotNil(t, out)
		w.seeds[out.ID] = tx
	}
	if db.DB.Name() == "postgres" {
		require.NoError(t, db.DB.Exec("ANALYZE bsv_transactions, bsv_outputs, bsv_user_utxos").Error)
	}
	return w
}

func setupAero(t testing.TB, n, wallets int) workload {
	connect, _ := startAerospike(t)
	client := connect()
	s := aero.New(client, "test", funder.NewPolicy(feeModel, 1))
	w := workload{retries: new(atomic.Int64), store: s, seeds: make(map[uint]*transaction.Transaction)}
	w.verify = aeroVerifier(client, s)
	for i := range wallets {
		w.users = append(w.users, i+1)
	}
	for i := range n {
		tx := seedTx(i)
		id := uint(i + 1)
		require.NoError(t, s.SeedMined(t.Context(), w.users[i%wallets], wdk.BasketNameForChange, wdk.OutPoint{TxID: tx.TxID().String()}, funder.Candidate{OutputID: id, Satoshis: 20000, EstimatedInputSize: txutils.P2PKHEstimatedInputSize}))
		w.seeds[id] = tx
	}
	return w
}

type post struct {
	user int
	ref  string
	id   string
	raw  []byte
}

func (w workload) create(ctx context.Context, i int) (post, error) {
	user := w.users[i%len(w.users)]
	ref := fmt.Sprintf("spend-%d", i)
	basket := wdk.BasketNameForChange
	var source *transaction.Transaction
	var change uint64
	err := w.retry(ctx, func() error {
		return w.store.FundAndSave(ctx, func(fund actionstore.Fund) (*entity.NewTx, error) {
			result, err := fund(funder.FundArgs{UserID: user, Basket: &walletentity.OutputBasket{Name: basket, MinimumDesiredUTXOValue: 1}, TargetSat: 19000, CurrentTxSize: 44, OutputCount: 1, Constraints: funder.Constraints{Tiers: []wdk.UTXOStatus{wdk.UTXOStatusMined}, MaxChangeOutputs: 1}})
			if err != nil {
				return nil, err
			}
			if len(result.AllocatedUTXOs) != 1 || result.ChangeOutputsCount != 1 {
				return nil, errors.New("unexpected funding shape")
			}
			id := result.AllocatedUTXOs[0].OutputID
			source = w.seeds[id]
			if source == nil {
				return nil, fmt.Errorf("unexpected selected input %d", id)
			}
			change = result.ChangeAmount.MustUInt64()
			return &entity.NewTx{
				UserID: user, Reference: ref, Status: wdk.TxStatusUnsigned, IsOutgoing: true, ReservedOutputIDs: []uint{id}, SpentOutputIDs: []uint{id},
				Outputs: []*entity.NewOutput{{Vout: 0, Satoshis: 19000, Type: wdk.OutputTypeP2PKH}, {Vout: 1, Satoshis: result.ChangeAmount, BasketName: &basket, Change: true, Type: wdk.OutputTypeP2PKH}},
			}, nil
		})
	})
	if err != nil {
		return post{}, err
	}
	raw := vectors.GivenTX().WithInputFromUTXO(source, 0).WithP2PKHOutput(19000).WithRecipient(vectors.Alice).WithP2PKHOutput(change).TX().Bytes()
	var id string
	err = w.retry(ctx, func() error {
		var queueErr error
		id, queueErr = w.store.QueueSigned(ctx, user, ref, raw)
		return queueErr
	})
	return post{id: id, raw: raw, ref: ref, user: user}, err
}

func (w workload) broadcast(ctx context.Context, p post) error {
	var raw []byte
	err := w.retry(ctx, func() error {
		var claimErr error
		raw, claimErr = w.store.ClaimForBroadcast(ctx, p.id)
		return claimErr
	})
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, p.raw) {
		return errors.New("post claim did not return queued transaction")
	}
	return w.retry(ctx, func() error { return w.store.ApplyAccepted(ctx, p.id) })
}

func TestWriteWorkload(t *testing.T) {
	w := setupSQL(t, 2, 2)
	for i := range 2 {
		p, err := w.create(t.Context(), i)
		require.NoError(t, err)
		require.NoError(t, w.broadcast(t.Context(), p))
	}
	s := w.store.(sqlWorkload)
	var count int64
	require.NoError(t, s.Repos.DB.Model(&models.Transaction{}).Where("status = ?", wdk.TxStatusUnproven).Count(&count).Error)
	require.EqualValues(t, 2, count)
}

// BenchmarkCommittedWrites runs the same signed write workload and waits for
// every queued action's verified post and committed acceptance.
func BenchmarkCommittedWrites(b *testing.B) {
	for _, engine := range []string{"Postgres", "Aerospike"} {
		for _, wallets := range []int{1, 8} {
			for _, workers := range []int{1, 8} {
				b.Run(fmt.Sprintf("%s/wallets_%d/workers_%d", engine, wallets, workers), func(b *testing.B) {
					var w workload
					if engine == "Postgres" {
						if _, ok := testmode.GetMode().(*testmode.PostgresMode); !ok {
							b.Skip("requires TEST_DB_MODE=postgres")
						}
						w = setupSQL(b, b.N, wallets)
					} else {
						w = setupAero(b, b.N, wallets)
					}
					runWrites(b, w, workers)
				})
			}
		}
	}
}

func runWrites(b *testing.B, w workload, workers int) {
	jobs := make(chan post, 32)
	ctx := b.Context()
	var next atomic.Int64
	posted := make([]post, b.N)
	var foreground, background sync.WaitGroup
	latencies := make([]time.Duration, b.N)
	var once sync.Once
	var firstErr error
	record := func(err error) {
		if err != nil {
			once.Do(func() { firstErr = err })
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range workers {
		background.Go(func() {
			for p := range jobs {
				err := w.broadcast(ctx, p)
				record(err)
			}
		})
		foreground.Go(func() {
			for {
				i := int(next.Add(1) - 1)
				if i >= b.N {
					return
				}
				start := time.Now()
				// Each operation retries its own conflicts against the same reference.
				p, err := w.create(ctx, i)
				latencies[i] = time.Since(start)
				record(err)
				if err == nil {
					posted[i] = p
					jobs <- p
				}
			}
		})
	}
	foreground.Wait()
	close(jobs)
	drain := time.Now()
	background.Wait()
	drainElapsed := time.Since(drain)
	b.StopTimer()
	require.NoError(b, firstErr)
	require.NoError(b, w.verify(ctx, posted))
	slices.Sort(latencies)
	for _, p := range []int{50, 95, 99} {
		b.ReportMetric(float64(latencies[(len(latencies)-1)*p/100].Microseconds()), fmt.Sprintf("fg-p%d-us", p))
	}
	b.ReportMetric(float64(drainElapsed.Microseconds()), "drain-us")
	b.ReportMetric(float64(w.retries.Load())/float64(b.N), "retries/op")
}

func (w workload) retry(ctx context.Context, fn func() error) error {
	for attempt := 1; ; attempt++ {
		err := fn()
		// Writers share a handful of queue records, so contention is the
		// workload. Retry with jittered backoff and a budget that outlasts it.
		if !errors.Is(err, wdk.ErrUTXOContention) || attempt >= 20 {
			return err
		}
		w.retries.Add(1)
		backoff := time.Duration(min(attempt, 8)) * 25 * time.Millisecond
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff/2 + rand.N(backoff/2+1)): //nolint:gosec // retry jitter, not security
		}
	}
}

func TestSQLSignedActionIsRecoverableBeforeQueuePromotion(t *testing.T) {
	w := setupSQL(t, 1, 1)
	r := w.store.(sqlWorkload).Repos
	stop := errors.New("queue promotion failed")
	updates := r.DB.Callback().Update()
	require.NoError(t, updates.Before("gorm:update").Register("test:fail-promotion", func(tx *gorm.DB) {
		if values, ok := tx.Statement.Dest.(map[string]any); ok && values["status"] == wdk.ProvenTxStatusUnsent {
			_ = tx.AddError(stop)
		}
	}))
	t.Cleanup(func() { _ = updates.Remove("test:fail-promotion") })
	_, err := w.create(t.Context(), 0)
	require.ErrorIs(t, err, stop)
	rows, err := r.FindKnownTxIDsByStatuses(t.Context(), []wdk.ProvenTxReqStatus{wdk.ProvenTxStatusUnsent, wdk.ProvenTxStatusSending})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	raw, err := r.FindKnownTxRawTx(t.Context(), rows[0].TxID)
	require.NoError(t, err)
	require.NotEmpty(t, raw)
}

func TestWriteWorkloadRejectsSkippedAcceptance(t *testing.T) {
	w := setupSQL(t, 1, 1)
	p, err := w.create(t.Context(), 0)
	require.NoError(t, err)
	_, err = w.store.ClaimForBroadcast(t.Context(), p.id)
	require.NoError(t, err)
	require.Error(t, w.verify(t.Context(), []post{p}))
	require.NoError(t, w.store.ApplyAccepted(t.Context(), p.id))
	require.NoError(t, w.verify(t.Context(), []post{p}))
	// Even an accepted known transaction is incomplete if its change vanished.
	r := w.store.(sqlWorkload).Repos
	require.NoError(t, r.DB.Where("user_id = ?", p.user).Delete(&models.UserUTXO{}).Error)
	require.Error(t, w.verify(t.Context(), []post{p}))
}
