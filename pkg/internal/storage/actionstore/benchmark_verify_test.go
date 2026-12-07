package actionstore_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	as "github.com/bsv-blockchain/aerospike-client-go/v8"
	"github.com/bsv-blockchain/aerospike-client-go/v8/types"
	"github.com/bsv-blockchain/go-sdk/transaction"

	aero "github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/actionstore/aerospike"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/repo"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// Each iteration spends one mined seed and creates one change output at vout 1.
// Read the measured actions after the workers drain, outside the timed interval.
func sqlVerifier(r *repo.Repositories) func(context.Context, []post) error {
	return func(ctx context.Context, posts []post) error {
		for _, p := range posts {
			var count int64
			err := r.DB.WithContext(ctx).Raw(`
                SELECT COUNT(*) FROM bsv_transactions t
                JOIN bsv_known_txes k ON k.tx_id = t.tx_id
                JOIN bsv_outputs o ON o.transaction_id = t.id AND o.user_id = t.user_id
                JOIN bsv_user_utxos u ON u.output_id = o.id AND u.user_id = t.user_id
                WHERE t.user_id = ? AND t.reference = ? AND t.tx_id = ? AND t.status = ?
                  AND k.status = ? AND k.raw_tx = ?
                  AND o.vout = 1 AND o.spendable AND o.change AND o.spent_by IS NULL
                  AND u.satoshis = o.satoshis AND u.basket_name = ? AND u.reserved_by_id IS NULL AND u.utxo_status = ?`,
				p.user, p.ref, p.id, wdk.TxStatusUnproven, wdk.ProvenTxStatusUnmined, p.raw,
				wdk.BasketNameForChange, wdk.UTXOStatusUnproven).Scan(&count).Error
			if err != nil {
				return err
			}
			if count != 1 {
				return fmt.Errorf("action %s (%s) has %d accepted change outputs", p.ref, p.id, count)
			}
		}
		return nil
	}
}

func aeroVerifier(client *as.Client, s *aero.Store) func(context.Context, []post) error {
	return func(ctx context.Context, posts []post) error {
		pending, err := s.Pending(ctx)
		if err != nil {
			return err
		}
		if len(pending) != 0 {
			return fmt.Errorf("%d actions still pending", len(pending))
		}
		// Read the signed bytes and actual funding-index entries independently of
		// the acceptance method. A skipped or partial update must fail the run.
		policy := as.NewPolicy()
		policy.ReadModeSC = as.ReadModeSCLinearize
		read := func(set, key string, target any) error {
			k, err := as.NewKey("test", set, key)
			if err != nil {
				return err
			}
			record, err := client.Get(policy, k, "data")
			if err != nil {
				return err
			}
			data, ok := record.Bins["data"].([]byte)
			if !ok {
				return fmt.Errorf("missing %s data for %s", set, key)
			}
			return json.Unmarshal(data, target)
		}
		for _, p := range posts {
			var action struct {
				Tx struct {
					TxID   string
					Status wdk.TxStatus
				}
				OutputIDs []uint
			}
			if err := read("wallet_action", fmt.Sprintf("%d/%s", p.user, p.ref), &action); err != nil {
				return err
			}
			if action.Tx.TxID != p.id || action.Tx.Status != wdk.TxStatusUnproven || len(action.OutputIDs) != 2 {
				return fmt.Errorf("action %s has txid %s and status %s", p.ref, action.Tx.TxID, action.Tx.Status)
			}
			var known struct {
				Status wdk.ProvenTxReqStatus
				Raw    []byte
			}
			if err := read("wallet_known", p.id, &known); err != nil {
				return err
			}
			if known.Status != wdk.ProvenTxStatusUnmined || !bytes.Equal(known.Raw, p.raw) {
				return fmt.Errorf("missing accepted transaction %s", p.id)
			}
			var outputID uint
			if err := read("wallet_outpoint", fmt.Sprintf("%d/%s.1", p.user, p.id), &outputID); err != nil {
				return err
			}
			if outputID != action.OutputIDs[1] {
				return fmt.Errorf("change outpoint for %s belongs to another action", p.ref)
			}
			tx, err := transaction.NewTransactionFromBytes(p.raw)
			if err != nil {
				return err
			}
			var coin struct {
				UserID   int
				OutputID uint
				Satoshis uint64
				Basket   string
				Status   wdk.UTXOStatus
				SpentBy  string
				Source   wdk.OutPoint
			}
			if err := read("wallet_coin", fmt.Sprintf("%d/%d", p.user, outputID), &coin); err != nil {
				return err
			}
			source := wdk.OutPoint{TxID: p.id, Vout: 1}
			if coin.UserID != p.user || coin.OutputID != outputID || coin.Source != source || coin.SpentBy != "" ||
				coin.Satoshis != tx.Outputs[1].Satoshis || coin.Basket != wdk.BasketNameForChange || coin.Status != wdk.UTXOStatusUnproven {
				return fmt.Errorf("change for %s is not an available unproven coin", p.ref)
			}
			for _, tier := range []wdk.UTXOStatus{wdk.UTXOStatusUnproven, wdk.UTXOStatusSending} {
				key, err := as.NewKey("test", "wallet_funding", fmt.Sprintf("%d/%s/%d/%s", p.user, tier, outputID%4, coin.Basket))
				if err != nil {
					return err
				}
				member := fmt.Sprintf("%016x%016x", coin.Satoshis, outputID)
				opPolicy := as.NewWritePolicy(0, 0)
				opPolicy.ReadModeSC = as.ReadModeSCLinearize
				record, ae := client.Operate(opPolicy, key, as.MapGetByKeyOp("coins", member, as.MapReturnType.COUNT))
				if ae != nil {
					if tier == wdk.UTXOStatusSending && ae.Matches(types.KEY_NOT_FOUND_ERROR) {
						continue
					}
					return ae
				}
				expected := 0
				if tier == wdk.UTXOStatusUnproven {
					expected = 1
				}
				if record.Bins["coins"] != expected {
					return fmt.Errorf("wrong %s index membership for %s", tier, p.ref)
				}
			}
		}
		return nil
	}
}
