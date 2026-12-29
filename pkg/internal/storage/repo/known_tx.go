package repo

import (
	"context"
	"errors"
	"fmt"
	stdslices "slices"
	"strings"
	"time"

	"github.com/go-softwarelab/common/pkg/seq"
	"github.com/go-softwarelab/common/pkg/seq2"
	"github.com/go-softwarelab/common/pkg/slices"
	"go.opentelemetry.io/otel/attribute"
	"gorm.io/gen"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	pkgentity "github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/genquery"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/scopes"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/dbretry"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/history"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/queryopts"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/tracing"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const errFmtDBTransaction = "db transaction failed: %w"

// statusColumn is the shared column name used by the status writers.
const statusColumn = "status"

const (
	maxDepthOfRecursion = 1000
)

type KnownTx struct {
	db    *gorm.DB
	query *genquery.Query
	retry *dbretry.Policy
}

func NewKnownTxRepo(db *gorm.DB, query *genquery.Query, retry *dbretry.Policy) *KnownTx {
	return &KnownTx{db: db, query: query, retry: retry}
}

func (p *KnownTx) UpsertKnownTx(ctx context.Context, req *entity.UpsertKnownTx, txNote history.Builder) error {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-UpsertKnownTx", attribute.String("TxID", req.TxID))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	err = runInTransaction(ctx, p.db, p.retry, func(tx *gorm.DB) error {
		return upsertKnownTx(tx, req, txNote)
	})
	if err != nil {
		return fmt.Errorf("failed to upsert known tx: %w", err)
	}
	return nil
}

func (p *KnownTx) UpdateKnownTxStatus(ctx context.Context, txID string, status wdk.ProvenTxReqStatus, skipForStatuses []wdk.ProvenTxReqStatus, txNotes []history.Builder) error {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-UpdateKnownTxStatus", attribute.String("TxID", txID), attribute.String("Status", string(status)))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	return updateKnownTxStatus(p.db.WithContext(ctx), txID, status, skipForStatuses, txNotes)
}

// UpdateBroadcasterStatus stores the broadcaster status of a tx, never moving it backwards.
// It leaves updated_at alone: the reorg re-prove delay is measured from it.
func (p *KnownTx) UpdateBroadcasterStatus(ctx context.Context, txID string, status wdk.StandardizedTxStatus) error {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-UpdateBroadcasterStatus", attribute.String("TxID", txID), attribute.String("Status", string(status)))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	overwritable := status.OverwritableBroadcasterStatuses()
	if len(overwritable) == 0 {
		return nil
	}

	err = p.db.WithContext(ctx).Model(&models.KnownTx{}).
		Where("tx_id = ? AND broadcaster_status IN ?", txID, overwritable).
		UpdateColumn("broadcaster_status", status).
		Error
	if err != nil {
		return fmt.Errorf("failed to update broadcaster status of known tx %s: %w", txID, err)
	}
	return nil
}

// KnownTxNeverPostedStatuses are the KnownTx statuses that carry no post attempt yet:
// the transaction is queued or freshly recorded, but was never handed to a broadcaster.
var KnownTxNeverPostedStatuses = []wdk.ProvenTxReqStatus{
	wdk.ProvenTxStatusUnprocessed,
	wdk.ProvenTxStatusUnsent,
	wdk.ProvenTxStatusNoSend,
}

// ParkUnbroadcastKnownTx marks a KnownTx as invalidTx so that no broadcast pipeline picks
// it up again. It is guarded to transactions that provably never reached the network:
// a never-posted status, was_broadcast still false and no recorded attempt. Returns
// applied=false (writing nothing) when the guard holds.
//
// This is the KnownTx half of a pre-broadcast abort: releasing the reserved inputs while
// leaving the shared KnownTx broadcastable would let send_waiting post a transaction whose
// inputs are spendable again - a real double spend.
func (p *KnownTx) ParkUnbroadcastKnownTx(ctx context.Context, txID string, txNotes []history.Builder) (bool, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-ParkUnbroadcastKnownTx", attribute.String("TxID", txID))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	applied := false
	err = runInTransaction(ctx, p.db, p.retry, func(tx *gorm.DB) error {
		result := tx.Model(&models.KnownTx{}).
			Where("tx_id = ?", txID).
			Where("status IN ?", KnownTxNeverPostedStatuses).
			Where("was_broadcast = ?", false).
			Where("attempts = ?", 0).
			UpdateColumns(map[string]any{
				statusColumn: wdk.ProvenTxStatusInvalid,
			})
		if result.Error != nil {
			return fmt.Errorf("failed to park known tx %s: %w", txID, result.Error)
		}
		if result.RowsAffected == 0 {
			return nil
		}
		applied = true

		return addTxNotes(tx, slices.Map(txNotes, func(note history.Builder) *pkgentity.TxHistoryNote {
			return note.Entity(txID)
		}))
	})
	if err != nil {
		return false, err
	}

	return applied, nil
}

// KnownTxClaimableForBroadcastStatuses are the statuses a transaction can be claimed for a
// post from: it is waiting to be sent, explicitly parked by its owner (noSend, sent later via
// sendWith), or a previous attempt ended without network evidence and is being retried.
//
// Everything else is excluded on purpose: statuses that already carry network evidence, the
// terminal failures - which is what an abort parks a transaction as - and 'unfail', which is
// re-checking an earlier failure.
var KnownTxClaimableForBroadcastStatuses = []wdk.ProvenTxReqStatus{
	wdk.ProvenTxStatusUnprocessed,
	wdk.ProvenTxStatusUnsent,
	wdk.ProvenTxStatusSending,
	wdk.ProvenTxStatusNoSend,
	wdk.ProvenTxStatusNonFinal,
	wdk.ProvenTxStatusUnknown,
}

// QueueDelayedBroadcast persists the recoverable queue entry and promotes its
// unspent wallet change in one commit. An abort or post claim that wins the
// KnownTx row first must never be undone by a delayed producer.
func (p *KnownTx) QueueDelayedBroadcast(ctx context.Context, txID string) (wdk.ProvenTxReqStatus, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-QueueDelayedBroadcast", attribute.String("TxID", txID))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	status := wdk.ProvenTxStatusUnsent
	err = runInTransaction(ctx, p.db, p.retry, func(tx *gorm.DB) error {
		result := tx.Model(&models.KnownTx{}).
			Where("tx_id = ? AND status IN ?", txID, []wdk.ProvenTxReqStatus{
				wdk.ProvenTxStatusUnprocessed, wdk.ProvenTxStatusUnsent, wdk.ProvenTxStatusNoSend,
				wdk.ProvenTxStatusUnknown, wdk.ProvenTxStatusNonFinal,
			}).
			UpdateColumn(statusColumn, wdk.ProvenTxStatusUnsent)
		if result.Error != nil {
			return result.Error
		}

		if result.RowsAffected == 0 {
			var known models.KnownTx
			if e := tx.Select("status").First(&known, "tx_id = ?", txID).Error; e != nil {
				return e
			}
			status = known.Status
			// MySQL can report zero changed rows for an already-unsent row.
			if status != wdk.ProvenTxStatusUnsent {
				return nil
			}
		}
		status = wdk.ProvenTxStatusUnsent
		if e := tx.Model(&models.Transaction{}).
			Where("tx_id = ? AND status = ?", txID, wdk.TxStatusUnprocessed).
			Update(statusColumn, wdk.TxStatusSending).Error; e != nil {
			return e
		}
		return indexSendingChange(ctx, p.query.BindTx(tx), txID)
	})
	if err != nil {
		return "", fmt.Errorf("queue delayed broadcast for %s: %w", txID, err)
	}
	return status, nil
}

// ClaimKnownTxsForBroadcast takes ownership of the given transactions for an imminent post:
// it moves every claimable row to 'sending' (flagging was_broadcast) and returns the txIDs
// that were actually claimed.
//
// It is the gate that makes a parked KnownTx an effective stop signal: a transaction that
// was aborted (or otherwise moved out of a claimable status) is not returned, so callers
// must not post it. Claiming immediately before the post also prevents a queued in-memory
// broadcast from racing an abort that already released the transaction's inputs.
func (p *KnownTx) ClaimKnownTxsForBroadcast(ctx context.Context, txIDs []string) ([]string, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-ClaimKnownTxsForBroadcast")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if len(txIDs) == 0 {
		return nil, nil
	}

	var claimed []string
	err = runInTransaction(ctx, p.db, p.retry, func(tx *gorm.DB) error {
		var rows []*models.KnownTx
		// Hold the rows until the guarded update commits. Otherwise an abort
		// between this SELECT and UPDATE can leave an unclaimed ID in the result.
		rowsToClaim := tx.Model(&models.KnownTx{}).Order("tx_id")
		if tx.Name() != "sqlite" {
			rowsToClaim = rowsToClaim.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if findErr := rowsToClaim.Select("tx_id").
			Where("tx_id IN ?", txIDs).
			Where(statusInCondition, KnownTxClaimableForBroadcastStatuses).
			Find(&rows).Error; findErr != nil {
			return fmt.Errorf("failed to find claimable known txs: %w", findErr)
		}

		claimed = slices.Map(rows, func(row *models.KnownTx) string { return row.TxID })
		if len(claimed) == 0 {
			return nil
		}

		if updateErr := tx.Model(&models.KnownTx{}).
			Where("tx_id IN ?", claimed).
			Where(statusInCondition, KnownTxClaimableForBroadcastStatuses).
			UpdateColumns(map[string]any{
				statusColumn:    wdk.ProvenTxStatusSending,
				"was_broadcast": true,
				// Set on the first claim (and on the first claim after a requeue cleared it),
				// so the proof wait starts when the post starts, not when the row was created.
				"broadcast_at": gorm.Expr("COALESCE(broadcast_at, ?)", time.Now()),
			}).Error; updateErr != nil {
			return fmt.Errorf("failed to claim known txs for broadcast: %w", updateErr)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return claimed, nil
}

// UpsertKnownTxs upserts many known txs, writing one history note per tx built from txNote, in a
// single database transaction. Each request has the semantics of UpsertKnownTx.
//
// With InsertBatchSize > 0 (see defs.Database) and requests that are unique per tx id and carry no
// SkipForStatuses, the known txs go out as multi-row INSERT ... ON CONFLICT DO UPDATE statements
// and the notes as one multi-row insert. Anything else, and the default of 0, runs the requests one
// by one through the single-row path.
func (p *KnownTx) UpsertKnownTxs(ctx context.Context, reqs []*entity.UpsertKnownTx, txNote history.Builder) error {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-UpsertKnownTxs", attribute.Int("Count", len(reqs)))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if len(reqs) == 0 {
		return nil
	}

	err = runInTransaction(ctx, p.db, p.retry, func(tx *gorm.DB) error {
		return upsertKnownTxs(tx, reqs, txNote)
	})
	if err != nil {
		return fmt.Errorf("failed to upsert known txs: %w", err)
	}

	return nil
}

func upsertKnownTxs(tx *gorm.DB, reqs []*entity.UpsertKnownTx, txNote history.Builder) error {
	if !canBatchKnownTxUpserts(tx, reqs) {
		for _, req := range reqs {
			if err := upsertKnownTx(tx, req, txNote); err != nil {
				return err
			}
		}

		return nil
	}

	rows := make([]*models.KnownTx, len(reqs))
	notes := make([]*pkgentity.TxHistoryNote, len(reqs))
	for i, req := range reqs {
		rows[i] = &models.KnownTx{
			TxID:         req.TxID,
			Status:       req.Status,
			RawTx:        req.RawTx,
			InputBeef:    req.InputBeef,
			WasBroadcast: req.Status.WasBroadcastStatus(),
		}
		notes[i] = txNote.Entity(req.TxID)
	}

	err := tx.Clauses(knownTxUpsertConflict(nil)).CreateInBatches(rows, InsertBatchSize(tx)).Error
	if err != nil {
		return fmt.Errorf("cannot save known txs: %w", err)
	}

	return addTxNotes(tx, notes)
}

// canBatchKnownTxUpserts tells whether the requests may be written as multi-row upserts without
// changing the result: batching is on, the engine reports guarded skips reliably, no request has a
// skip list and no tx id repeats (Postgres rejects an upsert touching a row twice).
func canBatchKnownTxUpserts(tx *gorm.DB, reqs []*entity.UpsertKnownTx) bool {
	if InsertBatchSize(tx) <= 0 || tx.Name() == "mysql" {
		return false
	}

	seen := make(map[string]struct{}, len(reqs))
	for _, req := range reqs {
		if len(req.SkipForStatuses) > 0 {
			return false
		}
		if _, dup := seen[req.TxID]; dup {
			return false
		}
		seen[req.TxID] = struct{}{}
	}

	return true
}

// knownTxUpsertConflict is the ON CONFLICT clause shared by the single and multi-row upserts.
// skipStatuses, when not empty, guards the update branch.
func knownTxUpsertConflict(skipStatuses []wdk.ProvenTxReqStatus) clause.OnConflict {
	current := func(column string) clause.Column {
		return clause.Column{Table: clause.CurrentTable, Name: column}
	}
	excluded := func(column string) clause.Column {
		return clause.Column{Table: "excluded", Name: column}
	}

	onConflict := clause.OnConflict{
		Columns: []clause.Column{{Name: "tx_id"}},
		DoUpdates: clause.Assignments(map[string]any{
			statusColumn: excluded(statusColumn),
			"raw_tx":     excluded("raw_tx"),
			"input_beef": excluded("input_beef"),
			"updated_at": excluded("updated_at"),
			"was_broadcast": clause.Expr{
				SQL:  "? OR ?",
				Vars: []any{current("was_broadcast"), excluded("was_broadcast")},
			},
		}),
	}
	if len(skipStatuses) > 0 {
		onConflict.Where = clause.Where{Exprs: []clause.Expression{
			clause.Expr{SQL: "? NOT IN ?", Vars: []any{current(statusColumn), skipStatuses}},
		}}
	}

	return onConflict
}

// upsertKnownTx writes the known tx and its history note. On SQLite and Postgres the write is a
// single INSERT ... ON CONFLICT DO UPDATE; MySQL keeps the read-modify-write path because its
// affected-rows count cannot tell a guarded skip from an unchanged row.
func upsertKnownTx(tx *gorm.DB, req *entity.UpsertKnownTx, txNote history.Builder) error {
	if tx.Name() == "mysql" {
		return upsertKnownTxReadModifyWrite(tx, req, txNote)
	}

	return upsertKnownTxSingleStatement(tx, req, txNote)
}

// upsertKnownTxSingleStatement is the one-statement form of upsertKnownTxReadModifyWrite.
//
// On conflict it overwrites status, raw_tx, input_beef (even with a nil request value), updated_at
// and sets was_broadcast = existing OR new. Every other column (created_at, attempts, notify,
// batch, merkle fields, ...) is left untouched, exactly like the full-row save of the loaded row.
// SkipForStatuses becomes a guard on the update branch; when it holds, no row is affected and
// no history note is written.
func upsertKnownTxSingleStatement(tx *gorm.DB, req *entity.UpsertKnownTx, txNote history.Builder) error {
	model := models.KnownTx{
		TxID:         req.TxID,
		Status:       req.Status,
		RawTx:        req.RawTx,
		InputBeef:    req.InputBeef,
		WasBroadcast: req.Status.WasBroadcastStatus(),
	}

	onConflict := knownTxUpsertConflict(req.SkipForStatuses)

	result := tx.Clauses(onConflict).Create(&model)
	if result.Error != nil {
		return fmt.Errorf("cannot save known tx: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		// the existing row is in one of the statuses that must not be overwritten
		return nil
	}

	return addTxNote(tx, txNote.Entity(req.TxID))
}

// upsertKnownTxReadModifyWrite is the original SELECT + UPDATE + INSERT implementation.
func upsertKnownTxReadModifyWrite(tx *gorm.DB, req *entity.UpsertKnownTx, txNote history.Builder) error {
	var model models.KnownTx
	err := tx.First(&model, "tx_id = ? ", req.TxID).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("cannot upsert known tx: %w", err)
	}

	for _, skipStatus := range req.SkipForStatuses {
		if model.Status == skipStatus {
			return nil
		}
	}

	model.Status = req.Status
	model.TxID = req.TxID
	model.RawTx = req.RawTx
	model.InputBeef = req.InputBeef
	model.WasBroadcast = model.WasBroadcast || req.Status.WasBroadcastStatus()

	err = tx.Save(&model).Error
	if err != nil {
		return fmt.Errorf("cannot save known tx: %w", err)
	}

	return addTxNote(tx, txNote.Entity(req.TxID))
}

// FailKnownTxAsDoubleSpend atomically applies the terminal double-spend failure for a
// tx rejected by the network. The guarded KnownTx -> doubleSpend transition is evaluated
// by the database FIRST (skipForStatuses in the UPDATE's WHERE clause), and the dependent
// writes (Transactions -> failed, their spent outputs restored) execute only when that
// transition actually applied. When the guard holds - e.g. the tx completed concurrently
// while the rejection was being re-verified against the network - nothing is written and
// applied=false is returned.
func (p *KnownTx) FailKnownTxAsDoubleSpend(ctx context.Context, txID string, skipForStatuses []wdk.ProvenTxReqStatus, txNotes []history.Builder) (applied bool, err error) {
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-FailKnownTxAsDoubleSpend", attribute.String("TxID", txID))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	err = runInTransaction(ctx, p.db, p.retry, func(tx *gorm.DB) error {
		var txErr error
		applied, txErr = applyKnownTxStatusGuarded(tx, txID, wdk.ProvenTxStatusDoubleSpend, skipForStatuses, txNotes)
		if txErr != nil || !applied {
			return txErr
		}

		txErr = tx.Model(&models.Transaction{}).
			Where(p.query.Transaction.TxID.Eq(txID)).
			Updates(map[string]any{
				p.query.Transaction.Status.ColumnName().String(): wdk.TxStatusFailed,
			}).Error
		if txErr != nil {
			return fmt.Errorf("failed to update transaction status as failed: %w", txErr)
		}

		// Spent inputs are intentionally NOT restored to spendable here: a confirmed
		// double spend only proves a conflicting tx exists, not that this tx's original
		// spend is invalid. Restoring the input risks the wallet re-spending it and
		// creating a real double spend on top of the reported one, so the input is left
		// claimed (and effectively lost) rather than resurrected.

		return nil
	})
	if err != nil {
		return false, fmt.Errorf(errFmtDBTransaction, err)
	}
	return applied, nil
}

// AdvanceKnownTxToBroadcasted atomically advances a tx to the post-broadcast state the
// broadcast flow sets after a successful broadcast. The guarded KnownTx -> unmined
// transition is evaluated by the database FIRST (skipForStatuses in the UPDATE's WHERE
// clause), and the dependent writes (Transactions -> unproven, UTXOs for spendable change
// outputs) execute only when that transition actually applied. When the guard holds
// (e.g. the tx advanced concurrently) nothing is written and applied=false is returned.
//
// A tx that was requeued for rebroadcast (see demoteToSending) is moved to unproven
// only when networkEvidence is true. Otherwise its Transactions stay 'sending', so its
// change keeps the 'sending' tier: a bare acceptance says nothing about a tx the
// network already lost or rejected once.
func (p *KnownTx) AdvanceKnownTxToBroadcasted(ctx context.Context, txID string, skipForStatuses []wdk.ProvenTxReqStatus, txNotes []history.Builder, networkEvidence bool) (applied bool, err error) {
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-AdvanceKnownTxToBroadcasted", attribute.String("TxID", txID))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	err = runInTransaction(ctx, p.db, p.retry, func(tx *gorm.DB) error {
		var txErr error
		requeued, txErr := isRequeuedForRebroadcast(tx, txID)
		if txErr != nil {
			return txErr
		}

		applied, txErr = applyKnownTxStatusGuarded(tx, txID, wdk.ProvenTxStatusUnmined, skipForStatuses, txNotes)
		if txErr != nil || !applied {
			return txErr
		}

		if !requeued || networkEvidence {
			txErr = tx.Model(&models.Transaction{}).
				Where(p.query.Transaction.TxID.Eq(txID)).
				Updates(map[string]any{
					p.query.Transaction.Status.ColumnName().String(): wdk.TxStatusUnproven,
				}).Error
			if txErr != nil {
				return fmt.Errorf("failed to update transaction status as unproven: %w", txErr)
			}
		}

		if txErr = createUTXOsForSpendableOutputsByTxID(ctx, p.query.BindTx(tx), txID); txErr != nil {
			return fmt.Errorf("failed to make outputs spendable: %w", txErr)
		}

		return nil
	})
	if err != nil {
		return false, fmt.Errorf(errFmtDBTransaction, err)
	}
	return applied, nil
}

// applyKnownTxStatusGuarded is updateKnownTxStatus reporting whether the guarded update
// actually changed the row: skipForStatuses is evaluated by the database inside the
// UPDATE's WHERE clause, so concurrent transitions into a skipped status (e.g. completed)
// are detected reliably. Notes are recorded only when the update applied.
func applyKnownTxStatusGuarded(tx *gorm.DB, txID string, status wdk.ProvenTxReqStatus, skipForStatuses []wdk.ProvenTxReqStatus, txNotes []history.Builder) (bool, error) {
	query := tx.Model(&models.KnownTx{}).Where("tx_id = ? ", txID)
	if len(skipForStatuses) > 0 {
		query = query.Where("status NOT IN ? ", skipForStatuses)
	}

	updates := map[string]any{
		"status": status,
	}
	if status.WasBroadcastStatus() {
		updates["was_broadcast"] = true
		updates["broadcast_at"] = gorm.Expr("COALESCE(broadcast_at, ?)", time.Now())
	}

	result := query.UpdateColumns(updates)
	if result.Error != nil {
		return false, fmt.Errorf("failed to update known tx status: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return false, nil
	}

	err := addTxNotes(tx, slices.Map(txNotes, func(note history.Builder) *pkgentity.TxHistoryNote {
		return note.Entity(txID)
	}))
	if err != nil {
		return false, err
	}

	return true, nil
}

func updateKnownTxStatus(tx *gorm.DB, txID string, status wdk.ProvenTxReqStatus, skipForStatuses []wdk.ProvenTxReqStatus, txNotes []history.Builder) error {
	var model models.KnownTx

	query := tx.Model(&model).Where("tx_id = ? ", txID)
	if len(skipForStatuses) > 0 {
		query = query.Where("status NOT IN ? ", skipForStatuses)
	}

	updates := map[string]any{
		"status": status,
	}
	if status.WasBroadcastStatus() {
		updates["was_broadcast"] = true
		updates["broadcast_at"] = gorm.Expr("COALESCE(broadcast_at, ?)", time.Now())
	}

	result := query.UpdateColumns(updates)
	if result.Error != nil {
		return fmt.Errorf("failed to update known tx status: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("%w: known tx %s -> %s", ErrStatusUpdateSkipped, txID, status)
	}

	// History notes are recorded only for transitions that actually matched a row;
	// a skipped update (skip-list or absent row) must not leave misleading notes.
	err := addTxNotes(tx, slices.Map(txNotes, func(note history.Builder) *pkgentity.TxHistoryNote {
		return note.Entity(txID)
	}))
	if err != nil {
		return err
	}

	return nil
}

func (p *KnownTx) FindKnownTxRawTx(ctx context.Context, txID string) ([]byte, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-FindKnownTxRawTx", attribute.String("TxID", txID))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	var model models.KnownTx
	err = p.db.WithContext(ctx).
		Model(&model).
		Select("raw_tx").
		First(&model, "tx_id = ? ", txID).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to find raw tx of known tx: %w", err)
	}
	return model.RawTx, nil
}

func (p *KnownTx) FindKnownTxRawTxs(ctx context.Context, txIDs []string) (map[string][]byte, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-FindKnownTxRawTx", attribute.StringSlice("TxIDs", txIDs))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if len(txIDs) == 0 {
		return make(map[string][]byte), nil
	}

	var results []struct {
		TxID  string
		RawTx []byte
	}

	err = p.db.WithContext(ctx).
		Model(&models.KnownTx{}).
		Select("tx_id, raw_tx").
		Where("tx_id IN ?", txIDs).
		Scan(&results).Error
	if err != nil {
		return nil, fmt.Errorf("failed to batch fetch raw tx: %w", err)
	}

	rawTxMap := make(map[string][]byte)
	for _, r := range results {
		rawTxMap[r.TxID] = r.RawTx
	}
	return rawTxMap, nil
}

func (p *KnownTx) FindKnownTxStatuses(ctx context.Context, txIDs ...string) (map[string]wdk.ProvenTxReqStatus, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-FindKnownTxStatuses", attribute.StringSlice("TxIDs", txIDs))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	var rows []*models.KnownTx
	err = p.db.WithContext(ctx).
		Model(&models.KnownTx{}).
		Select("status, tx_id").
		Where("tx_id IN (?)", txIDs).
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to find proven tx statuses for list of txIDs: %w", err)
	}

	txIDStatuses := seq.MapTo(seq.FromSlice(rows), func(row *models.KnownTx) (string, wdk.ProvenTxReqStatus) {
		return row.TxID, row.Status
	})

	return seq2.CollectToMap(txIDStatuses), nil
}

func (p *KnownTx) AllKnownTxsExist(ctx context.Context, txIDs []string, sourceTxsStatusFilter []wdk.ProvenTxReqStatus) (bool, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-AllKnownTxsExist", attribute.StringSlice("TxIDs", txIDs))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	var model models.KnownTx
	query := p.db.WithContext(ctx).
		Model(&model).
		Select("tx_id").
		Where("tx_id IN (?) ", txIDs).
		Where("raw_tx IS NOT NULL").
		Where("LENGTH(raw_tx) > 0").
		Where("input_beef IS NOT NULL").
		Where("LENGTH(input_beef) > 0")

	if len(sourceTxsStatusFilter) > 0 {
		query = query.Where("status IN ? ", sourceTxsStatusFilter)
	}

	var count int64
	err = query.Count(&count).Error
	if err != nil {
		return false, fmt.Errorf("failed to check if known transactions exist: %w", err)
	}

	return count == int64(len(txIDs)), nil
}

func (p *KnownTx) FindKnownTxIDsByStatuses(ctx context.Context, txStatus []wdk.ProvenTxReqStatus, opts ...queryopts.Options) ([]*entity.KnownTxForStatusSync, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-FindKnownTxIDsByStatuses")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	var rows []*models.KnownTx
	err = p.db.WithContext(ctx).
		Model(&models.KnownTx{}).
		Select("tx_id, status, attempts, was_broadcast, rebroadcast_attempts, batch").
		Scopes(scopes.FromQueryOpts(opts)...).
		Where("status IN ? ", txStatus).
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to find known tx ids by statuses: %w", err)
	}

	return mapKnownTxRowsForStatusSync(rows), nil
}

func (p *KnownTx) FindKnownTxIDsReadyForStatusSync(ctx context.Context, txStatus []wdk.ProvenTxReqStatus, reorgReproveDelay time.Duration, broadcastBefore *time.Time, after *entity.KnownTxSyncCursor, limit int) ([]*entity.KnownTxForStatusSync, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-FindKnownTxIDsReadyForStatusSync")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	// One branch per status, merged: with a single status each branch reads the
	// (status, created_at, tx_id) index in page order and stops at the limit. A status IN (...)
	// filter gives no such order, so every page would read and sort the whole backlog.
	branchStatuses := readyForStatusSyncStatuses(txStatus)
	branches := make([]string, 0, len(branchStatuses))
	args := make([]any, 0, len(branchStatuses)+1)
	for _, status := range branchStatuses {
		branches = append(branches, "SELECT * FROM (?) AS due_in_status")
		args = append(args, p.readyForStatusSyncInStatus(ctx, status, reorgReproveDelay, broadcastBefore, after, limit))
	}
	sql := "SELECT * FROM (" + strings.Join(branches, " UNION ALL ") + ") AS due ORDER BY created_at ASC, tx_id ASC"
	if limit > 0 {
		sql += " LIMIT ?"
		args = append(args, limit)
	}

	var rows []*models.KnownTx
	err = p.db.WithContext(ctx).Raw(sql, args...).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to find known tx ids ready for status sync: %w", err)
	}

	return mapKnownTxRowsForStatusSync(rows), nil
}

// readyForStatusSyncStatuses returns each status to look for once, unsent always among them:
// a requeued tx that was broadcast before may still get mined.
func readyForStatusSyncStatuses(txStatus []wdk.ProvenTxReqStatus) []wdk.ProvenTxReqStatus {
	statuses := make([]wdk.ProvenTxReqStatus, 0, len(txStatus)+1)
	for _, status := range append(stdslices.Clone(txStatus), wdk.ProvenTxStatusUnsent) {
		if !stdslices.Contains(statuses, status) {
			statuses = append(statuses, status)
		}
	}
	return statuses
}

// readyForStatusSyncInStatus is the query for the first page of due txs with the given status.
func (p *KnownTx) readyForStatusSyncInStatus(ctx context.Context, status wdk.ProvenTxReqStatus, reorgReproveDelay time.Duration, broadcastBefore *time.Time, after *entity.KnownTxSyncCursor, limit int) *gorm.DB {
	// Keyset paging in (created_at, tx_id) order: unlike OFFSET it neither skips nor repeats a
	// row when rows ahead of the cursor leave the set (proven) between pages.
	query := p.db.WithContext(ctx).
		Model(&models.KnownTx{}).
		Select("tx_id, status, attempts, was_broadcast, rebroadcast_attempts, batch, created_at").
		Where("status = ?", status).
		Order("created_at ASC").
		Order("tx_id ASC")
	if limit > 0 {
		query = query.Limit(limit)
	}
	if after != nil {
		// The plain created_at bound lets the index scan start at the cursor.
		query = query.Where("created_at >= ? AND (created_at > ? OR tx_id > ?)", after.CreatedAt, after.CreatedAt, after.TxID)
	}
	if status == wdk.ProvenTxStatusUnsent {
		query = query.Where("was_broadcast = ?", true)
	}
	if status == wdk.ProvenTxStatusReorg && reorgReproveDelay > 0 {
		// updated_at is set when HandleReorg clears the proof; attempt counters do not touch it.
		query = query.Where("updated_at <= ?", time.Now().Add(-reorgReproveDelay))
	}
	if broadcastBefore != nil {
		// A tx is overdue once it was posted before the cutoff. NULL broadcast_at means this
		// wallet never posted it (internalized, or a row older than the column), so no SSE
		// proof will come for it: it is overdue right away. The query is narrowed by status
		// first, so broadcast_at needs no index of its own.
		query = query.Where("(broadcast_at IS NULL OR broadcast_at < ?)", *broadcastBefore)
	}
	return query
}

func withReadyForStatusSyncFilter(query *gorm.DB, txStatus []wdk.ProvenTxReqStatus) *gorm.DB {
	statusesWithoutUnsent := make([]wdk.ProvenTxReqStatus, 0, len(txStatus))
	for _, status := range txStatus {
		if status == wdk.ProvenTxStatusUnsent {
			continue
		}
		statusesWithoutUnsent = append(statusesWithoutUnsent, status)
	}

	if len(statusesWithoutUnsent) == 0 {
		return query.Where("status = ? AND was_broadcast = ?", wdk.ProvenTxStatusUnsent, true)
	}

	return query.Where(
		"(status IN ? OR (status = ? AND was_broadcast = ?))",
		statusesWithoutUnsent,
		wdk.ProvenTxStatusUnsent,
		true,
	)
}

func (p *KnownTx) FindKnownTxIDsByStatusesNeedingFailureReview(ctx context.Context, txStatus []wdk.ProvenTxReqStatus, limit int) ([]*entity.KnownTxForStatusSync, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-FindKnownTxIDsByStatusesNeedingFailureReview")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if len(txStatus) == 0 {
		return nil, nil
	}

	if limit <= 0 {
		limit = 1000
	}

	knownTxTable := p.query.KnownTx.TableName()
	transactionTable := p.query.Transaction.TableName()
	outputTable := p.query.Output.TableName()

	var rows []*models.KnownTx
	err = p.db.WithContext(ctx).
		Model(&models.KnownTx{}).
		Select("tx_id, status, attempts, was_broadcast, rebroadcast_attempts, batch").
		Where("status IN ? ", txStatus).
		Where(fmt.Sprintf(`
			EXISTS (
				SELECT 1
				FROM %s
				LEFT JOIN %s
					ON %s.spent_by = %s.id
					AND %s.deleted_at IS NULL
				WHERE %s.tx_id = %s.tx_id
					AND %s.deleted_at IS NULL
					AND (%s.status <> ? OR %s.id IS NOT NULL)
			)
		`, transactionTable, outputTable, outputTable, transactionTable, outputTable, transactionTable, knownTxTable, transactionTable, transactionTable, outputTable), wdk.TxStatusFailed).
		Order(fmt.Sprintf("%s.created_at ASC", knownTxTable)).
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to find failed known tx ids needing review: %w", err)
	}

	return mapKnownTxRowsForStatusSync(rows), nil
}

func mapKnownTxRowsForStatusSync(rows []*models.KnownTx) []*entity.KnownTxForStatusSync {
	return slices.Map(rows, func(row *models.KnownTx) *entity.KnownTxForStatusSync {
		return &entity.KnownTxForStatusSync{
			TxID:                row.TxID,
			Attempts:            row.Attempts,
			RebroadcastAttempts: row.RebroadcastAttempts,
			Status:              row.Status,
			WasBroadcast:        row.WasBroadcast || row.Status.WasBroadcastStatus(),
			Batch:               row.Batch,
			CreatedAt:           row.CreatedAt,
		}
	})
}

func (p *KnownTx) UpdateKnownTxAsMined(ctx context.Context, knownTxAsMined *entity.KnownTxAsMined) error {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-UpdateKnownTxAsMined", attribute.String("TxID", knownTxAsMined.TxID))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	err = runInTransaction(ctx, p.db, p.retry, func(tx *gorm.DB) error {
		err = tx.Model(&models.KnownTx{}).
			Where(p.query.KnownTx.TxID.Eq(knownTxAsMined.TxID)).
			Updates(&models.KnownTx{
				Status:       wdk.ProvenTxStatusCompleted,
				WasBroadcast: true,
				BlockHash:    &knownTxAsMined.BlockHash,
				BlockHeight:  &knownTxAsMined.BlockHeight,
				MerklePath:   knownTxAsMined.MerklePath,
				MerkleRoot:   &knownTxAsMined.MerkleRoot,
				Notified:     true,
			}).Error
		if err != nil {
			return fmt.Errorf("failed to update known tx: %w", err)
		}

		err = addTxNotes(tx, slices.Map(knownTxAsMined.Notes, func(note history.Builder) *pkgentity.TxHistoryNote {
			return note.Entity(knownTxAsMined.TxID)
		}))
		if err != nil {
			return fmt.Errorf("failed to add tx notes: %w", err)
		}

		// NOTE: There can be multiple transactions with the same tx_id, so we need to update all of them.
		err = tx.Model(&models.Transaction{}).
			Where(p.query.Transaction.TxID.Eq(knownTxAsMined.TxID)).
			Updates(map[string]any{
				p.query.Transaction.Status.ColumnName().String(): wdk.TxStatusCompleted,
			}).Error
		if err != nil {
			return fmt.Errorf("failed to update transaction status as completed: %w", err)
		}

		err = tx.Model(&models.UserUTXO{}).
			Where(
				"output_id in (?)",
				tx.Model(&models.Output{}).
					Select("id").
					Where(
						"transaction_id in (?)",
						tx.Model(&models.Transaction{}).
							Select("id").
							Where(p.query.Transaction.TxID.Eq(knownTxAsMined.TxID)),
					),
			).
			Updates(map[string]any{
				p.query.UserUTXO.UTXOStatus.ColumnName().String(): wdk.UTXOStatusMined,
			}).Error
		if err != nil {
			return fmt.Errorf("failed to update user UTXO status as mined: %w", err)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf(errFmtDBTransaction, err)
	}
	return nil
}

func (p *KnownTx) IncreaseKnownTxAttemptsForTxIDs(ctx context.Context, txIDs []string) error {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-IncreaseKnownTxAttemptsForTxIDs", attribute.StringSlice("TxIDs", txIDs))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if len(txIDs) == 0 {
		return nil
	}

	// A single UPDATE is atomic on its own, so it skips GORM's default BEGIN/COMMIT wrap (two
	// extra round trips). Only this statement skips it; the connection default is unchanged.
	err = p.db.WithContext(ctx).Session(&gorm.Session{SkipDefaultTransaction: true}).Model(&models.KnownTx{}).
		Where("tx_id IN ? ", txIDs).
		UpdateColumn("attempts", gorm.Expr("attempts + 1")).Error
	if err != nil {
		return fmt.Errorf("failed to increase attempts for tx ids: %w", err)
	}
	return nil
}

func (p *KnownTx) ApplyProofTimeouts(ctx context.Context, attempts, maxRebroadcastAttempts uint64, statuses []wdk.ProvenTxReqStatus) ([]models.KnownTx, error) {
	var (
		err        error
		updatedTxs []models.KnownTx
	)
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-ApplyProofTimeouts", attribute.String("Attempts", fmt.Sprintf("%d", attempts)))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if attempts == 0 {
		return nil, nil
	}

	err = runInTransaction(ctx, p.db, p.retry, func(tx *gorm.DB) error {
		var timedOut []*models.KnownTx
		query := tx.Model(&models.KnownTx{}).
			Where("attempts >= ?", attempts)
		if len(statuses) > 0 {
			query = withReadyForStatusSyncFilter(query, statuses)
		}

		if findErr := query.
			Select("tx_id, status, attempts, was_broadcast, rebroadcast_attempts").
			Find(&timedOut).Error; findErr != nil {
			return fmt.Errorf("failed to find known transactions above attempts: %w", findErr)
		}

		updatedTxs = make([]models.KnownTx, 0, len(timedOut))
		for _, knownTx := range timedOut {
			updates := proofTimeoutUpdates(knownTx, maxRebroadcastAttempts)
			if updateErr := tx.Model(&models.KnownTx{}).
				Where("tx_id = ?", knownTx.TxID).
				UpdateColumns(updates).Error; updateErr != nil {
				return fmt.Errorf("failed to apply proof timeout for known transaction %s: %w", knownTx.TxID, updateErr)
			}
			if demoteErr := demoteToSending(tx, knownTx.TxID); demoteErr != nil {
				return demoteErr
			}

			knownTx.Status = updates["status"].(wdk.ProvenTxReqStatus)
			knownTx.Attempts = updates["attempts"].(uint64)
			knownTx.WasBroadcast = updates["was_broadcast"].(bool)
			knownTx.RebroadcastAttempts = updates["rebroadcast_attempts"].(uint64)
			updatedTxs = append(updatedTxs, *knownTx)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to apply proof timeouts: %w", err)
	}
	return updatedTxs, nil
}

// RequeueKnownTxForRebroadcast atomically demotes an in-flight broadcast tx back to the
// rebroadcast queue after an external (SSE) rejection that could not be confirmed as a
// double spend. The guarded transition applies only while the stored status is still one
// of fromStatuses (evaluated inside the UPDATE's WHERE clause), so a tx that completed
// concurrently is never clobbered. The rebroadcast budget mirrors ApplyProofTimeouts:
// within budget the tx returns to unsent (attempts reset, rebroadcast_attempts+1) for the
// send_waiting task to pick up; with the budget exhausted it fails terminally as invalid
// (the reviewKnownTxStatuses janitor cascades the user transaction failure).
func (p *KnownTx) RequeueKnownTxForRebroadcast(ctx context.Context, txID string, maxRebroadcastAttempts uint64, fromStatuses []wdk.ProvenTxReqStatus, txNotes []history.Builder) (newStatus wdk.ProvenTxReqStatus, applied bool, err error) {
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-RequeueKnownTxForRebroadcast", attribute.String("TxID", txID))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	err = runInTransaction(ctx, p.db, p.retry, func(tx *gorm.DB) error {
		var candidates []*models.KnownTx
		if findErr := tx.Model(&models.KnownTx{}).
			Where("tx_id = ? AND status IN ?", txID, fromStatuses).
			Select("tx_id, status, attempts, was_broadcast, rebroadcast_attempts").
			Limit(1).
			Find(&candidates).Error; findErr != nil {
			return fmt.Errorf("failed to find known transaction %s for rebroadcast requeue: %w", txID, findErr)
		}
		if len(candidates) == 0 {
			return nil
		}

		updates := proofTimeoutUpdates(candidates[0], maxRebroadcastAttempts)
		newStatus = updates["status"].(wdk.ProvenTxReqStatus)

		result := tx.Model(&models.KnownTx{}).
			Where("tx_id = ? AND status IN ?", txID, fromStatuses).
			UpdateColumns(updates)
		if result.Error != nil {
			return fmt.Errorf("failed to requeue known transaction %s for rebroadcast: %w", txID, result.Error)
		}
		if result.RowsAffected == 0 {
			return nil
		}
		applied = true

		if demoteErr := demoteToSending(tx, txID); demoteErr != nil {
			return demoteErr
		}

		return addTxNotes(tx, slices.Map(txNotes, func(note history.Builder) *pkgentity.TxHistoryNote {
			return note.Entity(txID)
		}))
	})
	if err != nil {
		return "", false, fmt.Errorf(errFmtDBTransaction, err)
	}
	return newStatus, applied, nil
}

// demoteToSending moves a transaction the network does not have, and its change,
// from 'unproven' back to 'sending'.
//
// A tx's change is promoted to 'unproven' on its first accepted broadcast. When the
// network later lost or rejected the tx and it was requeued for rebroadcast (or its
// proof budget ran out), that change stayed spendable by every non-delayed
// CreateAction, so new transactions kept building on a branch the network would
// never accept, each inheriting the rejection.
//
// BOTH the Transactions and the UserUTXOs move, because the paths that (re)create a
// UTXO for an existing Transaction derive its tier from Transaction.status
// (createUTXOsFromOutputs via ToUTXOStatus: abort, the fail_abandoned sweep, unfail, a
// repeated broadcast of an already-sent tx; and sync's utxoStatusByTxStatus). Demoting
// only the UTXO rows would be undone by the next of those.
//
// The tx stays 'sending' until there is network evidence: AdvanceKnownTxToBroadcasted
// and the broadcast flow do not promote a requeued tx (isRequeuedForRebroadcast) on a
// bare POST acceptance or RECEIVED / SENT_TO_NETWORK / ACCEPTED_BY_NETWORK; a SEEN_*
// or STUMP_PROCESSING event, a WhatsOnChain hit, or a proof does
// (PromoteRequeuedTxOnNetworkEvidence, UpdateKnownTxAsMined). Internalize, which
// derives a new user's tier from the KnownTx status instead, applies the same rule:
// it does not treat 'unmined' as network acceptance for a requeued tx (storeNewTx).
//
// Only this tx's own outputs move. Descendants built on its change before the requeue
// keep their tier until each is rejected or requeued itself.
//
// 'sending' keeps the change out of non-delayed funding in the privacy strategy
// (FindNotReservedUTXOsForUpdate includes it only for delayed broadcasts, which
// already accept unbroadcast parents). The throughput strategy respects it only
// through its spend policy: SpendTiers(mined_only / prefer_mined) excludes 'sending',
// but spend_policy 'any' includes it for every create, delayed or not, and so does
// every FuelShape fan-out, which always walks SpendTiers(SpendPolicyAny).
//
// Only 'unproven' rows are touched: 'completed'/'mined' belong to a tx the chain
// already has, and anything else is not spendable change of a broadcast tx.
func demoteToSending(tx *gorm.DB, txID string) error {
	err := tx.Model(&models.Transaction{}).
		Where("tx_id = ? AND status = ?", txID, wdk.TxStatusUnproven).
		Update("status", wdk.TxStatusSending).Error
	if err != nil {
		return fmt.Errorf("failed to demote transaction %s to sending: %w", txID, err)
	}

	err = tx.Model(&models.UserUTXO{}).
		Where("utxo_status = ?", wdk.UTXOStatusUnproven).
		Where(
			"output_id in (?)",
			tx.Model(&models.Output{}).
				Select("id").
				Where(
					"transaction_id in (?)",
					tx.Model(&models.Transaction{}).
						Select("id").
						Where("tx_id = ?", txID),
				),
		).
		Update("utxo_status", wdk.UTXOStatusSending).Error
	if err != nil {
		return fmt.Errorf("failed to demote change of requeued transaction %s: %w", txID, err)
	}
	return nil
}

// isRequeuedForRebroadcast reports whether the KnownTx was ever put back in the
// rebroadcast queue after a broadcast (rebroadcast_attempts > 0), i.e. the network
// lost or rejected it at least once. Such a tx is promoted back to 'unproven' only on
// network evidence; see demoteToSending.
func isRequeuedForRebroadcast(tx *gorm.DB, txID string) (bool, error) {
	var count int64
	err := tx.Model(&models.KnownTx{}).
		Where("tx_id = ? AND rebroadcast_attempts > 0", txID).
		Count(&count).Error
	if err != nil {
		return false, fmt.Errorf("failed to check whether known transaction %s was requeued: %w", txID, err)
	}
	return count > 0, nil
}

// IsRequeuedForRebroadcast is isRequeuedForRebroadcast for callers outside a gorm
// transaction (the broadcast flow's unit of work).
func (p *KnownTx) IsRequeuedForRebroadcast(ctx context.Context, txID string) (bool, error) {
	return isRequeuedForRebroadcast(p.db.WithContext(ctx), txID)
}

// IsAwaitingNetworkEvidence reports whether the tx was requeued for rebroadcast and
// has not been promoted since: rebroadcast_attempts > 0, at least one user's
// Transaction for it is still 'sending', and none is 'unproven' or 'completed'.
//
// rebroadcast_attempts is never reset, so on its own it means "was requeued at some
// point". demoteToSending and PromoteRequeuedTxOnNetworkEvidence move every user's
// copy together, so the state of the existing copies tells whether evidence has
// arrived since the last requeue.
func (p *KnownTx) IsAwaitingNetworkEvidence(ctx context.Context, txID string) (bool, error) {
	db := p.db.WithContext(ctx)
	requeued, err := isRequeuedForRebroadcast(db, txID)
	if err != nil || !requeued {
		return false, err
	}

	var counts struct {
		Sending  int64
		Promoted int64
	}
	err = db.Model(&models.Transaction{}).
		Select(
			"COUNT(CASE WHEN status = ? THEN 1 END) AS sending, COUNT(CASE WHEN status IN ? THEN 1 END) AS promoted",
			wdk.TxStatusSending,
			[]wdk.TxStatus{wdk.TxStatusUnproven, wdk.TxStatusCompleted},
		).
		Where("tx_id = ?", txID).
		Scan(&counts).Error
	if err != nil {
		return false, fmt.Errorf("failed to read transaction states of %s: %w", txID, err)
	}
	return counts.Sending > 0 && counts.Promoted == 0, nil
}

// PromoteRequeuedTxOnNetworkEvidence moves a requeued tx that is already back in
// flight (KnownTx unmined after a rebroadcast) from 'sending' to 'unproven', and its
// change with it, once there is network evidence for it. A no-op (applied=false) for
// a tx that was never requeued or is not 'sending'. See demoteToSending.
func (p *KnownTx) PromoteRequeuedTxOnNetworkEvidence(ctx context.Context, txID string, txNotes []history.Builder) (applied bool, err error) {
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-PromoteRequeuedTxOnNetworkEvidence", attribute.String("TxID", txID))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	err = runInTransaction(ctx, p.db, p.retry, func(tx *gorm.DB) error {
		requeued, txErr := isRequeuedForRebroadcast(tx, txID)
		if txErr != nil || !requeued {
			return txErr
		}

		result := tx.Model(&models.Transaction{}).
			Where("tx_id = ? AND status = ?", txID, wdk.TxStatusSending).
			Update("status", wdk.TxStatusUnproven)
		if result.Error != nil {
			return fmt.Errorf("failed to promote requeued transaction %s to unproven: %w", txID, result.Error)
		}
		if result.RowsAffected == 0 {
			return nil
		}
		applied = true

		if txErr = createUTXOsForSpendableOutputsByTxID(ctx, p.query.BindTx(tx), txID); txErr != nil {
			return fmt.Errorf("failed to make outputs spendable: %w", txErr)
		}

		return addTxNotes(tx, slices.Map(txNotes, func(note history.Builder) *pkgentity.TxHistoryNote {
			return note.Entity(txID)
		}))
	})
	if err != nil {
		return false, fmt.Errorf(errFmtDBTransaction, err)
	}
	return applied, nil
}

func proofTimeoutUpdates(knownTx *models.KnownTx, maxRebroadcastAttempts uint64) map[string]any {
	wasBroadcast := knownTx.WasBroadcast || knownTx.Status.WasBroadcastStatus()
	if wasBroadcast && (maxRebroadcastAttempts == 0 || knownTx.RebroadcastAttempts < maxRebroadcastAttempts) {
		return map[string]any{
			"status":               wdk.ProvenTxStatusUnsent,
			"attempts":             uint64(0),
			"was_broadcast":        true,
			"rebroadcast_attempts": knownTx.RebroadcastAttempts + 1,
			"broadcast_at":         nil,
			"broadcaster_status":   "",
		}
	}

	return map[string]any{
		"status":               wdk.ProvenTxStatusInvalid,
		"attempts":             knownTx.Attempts,
		"was_broadcast":        wasBroadcast,
		"rebroadcast_attempts": knownTx.RebroadcastAttempts,
	}
}

func (p *KnownTx) FindKnownTxs(ctx context.Context, spec *pkgentity.KnownTxReadSpecification, opts ...queryopts.Options) ([]*pkgentity.KnownTx, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-FindKnownTxs")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	table := &p.query.KnownTx

	txNoteScope := func(dao gen.Dao) gen.Dao {
		if !spec.IncludeHistoryNotes {
			return dao
		}

		return dao.Preload(table.TxNotes)
	}

	scopesToApply := append(scopes.FromQueryOptsForGen(table, opts), txNoteScope)

	transactions, err := table.WithContext(ctx).
		Scopes(scopesToApply...).
		Where(p.conditionsBySpec(spec)...).
		Find()
	if err != nil {
		return nil, fmt.Errorf("failed to find known transactions: %w", err)
	}

	return slices.Map(transactions, mapModelToEntityKnownTx), nil
}

func (p *KnownTx) CountKnownTxs(ctx context.Context, spec *pkgentity.KnownTxReadSpecification, opts ...queryopts.Options) (int64, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-CountKnownTxs")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	table := &p.query.KnownTx

	count, err := table.WithContext(ctx).
		Scopes(scopes.FromQueryOptsForGen(table, opts)...).
		Where(p.conditionsBySpec(spec)...).
		Count()
	if err != nil {
		return 0, fmt.Errorf("failed to count known transactions: %w", err)
	}

	return count, nil
}

func (p *KnownTx) SetBatchForKnownTxs(ctx context.Context, txIDs []string, batch string) error {
	var err error
	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-SetBatchForKnownTxs", attribute.StringSlice("TxIDs", txIDs), attribute.String("Batch", batch))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if len(txIDs) == 0 {
		return nil
	}

	err = p.db.WithContext(ctx).Model(&models.KnownTx{}).
		Where("tx_id IN ? ", txIDs).
		UpdateColumn("batch", batch).Error
	if err != nil {
		return fmt.Errorf("failed to set batch for known transactions: %w", err)
	}
	return nil
}

func (p *KnownTx) conditionsBySpec(spec *pkgentity.KnownTxReadSpecification) []gen.Condition {
	if spec == nil {
		return nil
	}

	table := &p.query.KnownTx
	var conditions []gen.Condition
	if spec.TxID != nil {
		conditions = append(conditions, table.TxID.Eq(*spec.TxID))
	}
	if len(spec.TxIDs) > 0 {
		conditions = append(conditions, table.TxID.In(spec.TxIDs...))
	}
	if spec.Attempts != nil {
		conditions = append(conditions, cmpCondition(table.Attempts, spec.Attempts))
	}
	if spec.Status != nil {
		conditions = append(conditions, cmpCondition(table.Status, spec.Status.ToStringComparable()))
	}
	if spec.BroadcasterStatus != nil {
		conditions = append(conditions, cmpCondition(table.BroadcasterStatus, spec.BroadcasterStatus.ToStringComparable()))
	}
	if spec.Notified != nil {
		conditions = append(conditions, cmpBoolCondition(table.Notified, spec.Notified))
	}
	if spec.BlockHeight != nil {
		conditions = append(conditions, cmpCondition(table.BlockHeight, spec.BlockHeight))
	}
	if spec.MerkleRoot != nil {
		conditions = append(conditions, cmpCondition(table.MerkleRoot, spec.MerkleRoot))
	}
	if spec.BlockHash != nil {
		conditions = append(conditions, cmpCondition(table.BlockHash, spec.BlockHash))
	}

	return conditions
}

// InvalidateMerkleProofsByBlockHash sets MerklePath, BlockHeight, MerkleRoot, and BlockHash
// to NULL for all KnownTx records where BlockHash matches any of the provided hashes.
// Also sets status to 'reorg' so CheckForProofsTask will re-fetch proofs.
// Adds a history note to each affected transaction.
// Returns the number of affected records.
func (p *KnownTx) InvalidateMerkleProofsByBlockHash(ctx context.Context, blockHashes []string) (int64, error) {
	var err error

	ctx, span := tracing.StartTracing(ctx, "Repository-KnownTx-InvalidMerkleProofsByClockHash",
		attribute.Int("block_hashes_count", len(blockHashes)))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if len(blockHashes) == 0 {
		return 0, nil
	}

	var affected int64

	err = runInTransaction(ctx, p.db, p.retry, func(tx *gorm.DB) error {
		var affectedTxs []struct {
			TxID      string
			BlockHash string
		}

		if err = tx.Model(&models.KnownTx{}).
			Select("tx_id", "block_hash").
			Where("block_hash IN ?", blockHashes).
			Find(&affectedTxs).Error; err != nil {
			return fmt.Errorf("failed to find affected transactions: %w", err)
		}
		if len(affectedTxs) == 0 {
			return nil
		}

		res := tx.Model(&models.KnownTx{}).
			Where("block_hash IN ?", blockHashes).
			Updates(map[string]any{
				"merkle_path":   nil,
				"block_height":  nil,
				"merkle_root":   nil,
				"block_hash":    nil,
				"attempts":      0,
				"was_broadcast": true,
				"status":        wdk.ProvenTxStatusReorg,
				// The broadcaster reports the tx again for its new block.
				"broadcaster_status": "",
				// Restart the proof wait: the re-mined proof is expected over SSE first.
				// NULL stays NULL: this wallet never posted the tx, so no SSE re-proof comes.
				"broadcast_at": gorm.Expr("CASE WHEN broadcast_at IS NULL THEN broadcast_at ELSE ? END", time.Now()),
			})
		if res.Error != nil {
			err = res.Error
			return fmt.Errorf("failed to invalidate merkle proofs: %w", err)
		}

		affected = res.RowsAffected

		// add history notes about reorg
		notes := make([]*pkgentity.TxHistoryNote, 0, len(affectedTxs))
		for _, tx := range affectedTxs {
			note := history.NewBuilder().
				ReorgInvalidatedProof(tx.BlockHash).
				Entity(tx.TxID)
			notes = append(notes, note)
		}

		if notesErr := addTxNotes(tx, notes); notesErr != nil {
			return fmt.Errorf("failed to add reorg history notes: %w", notesErr)
		}

		return nil
	})

	return affected, err
}

func mapModelToEntityKnownTx(model *models.KnownTx) *pkgentity.KnownTx {
	if model == nil {
		return nil
	}

	knownTx := &pkgentity.KnownTx{
		CreatedAt:           model.CreatedAt,
		UpdatedAt:           model.UpdatedAt,
		TxID:                model.TxID,
		Status:              model.Status,
		BroadcasterStatus:   model.BroadcasterStatus,
		Attempts:            model.Attempts,
		Notified:            model.Notified,
		WasBroadcast:        model.WasBroadcast || model.Status.WasBroadcastStatus(),
		RebroadcastAttempts: model.RebroadcastAttempts,
		RawTx:               model.RawTx,
		InputBEEF:           model.InputBeef,
		BlockHeight:         model.BlockHeight,
		MerklePath:          model.MerklePath,
		MerkleRoot:          model.MerkleRoot,
		BlockHash:           model.BlockHash,
	}

	if model.TxNotes != nil {
		knownTx.TxNotes = slices.Map(model.TxNotes, mapModelToEntityTxNote)
	}

	return knownTx
}
