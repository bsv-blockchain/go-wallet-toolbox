package aerospike

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	as "github.com/bsv-blockchain/aerospike-client-go/v8"
	"github.com/bsv-blockchain/aerospike-client-go/v8/types"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

// owner addresses a user-specific transaction. The signed bytes, post claim
// and broadcast result are shared by every wallet observing the same txid.
type owner struct {
	User int
	Ref  string
}
type knownTx struct {
	Raw    []byte
	Status wdk.ProvenTxReqStatus
	Owners []owner
}

func (s *Store) resolveAction(w *as.WritePolicy, o owner) (*as.Key, action, error) {
	key, err := s.walletKey("wallet_action", o.User, o.Ref)
	var a action
	if err != nil {
		return nil, a, err
	}
	ok, err := s.get(w.Txn, key, &a)
	if err == nil && !ok {
		err = fmt.Errorf("action %q does not exist for wallet %d", o.Ref, o.User)
	}
	return key, a, err
}

func (s *Store) knownKey(txID string) (*as.Key, error) {
	return as.NewKey(s.namespace, "wallet_known", txID)
}

func (s *Store) queueKey(shard int) (*as.Key, error) {
	return as.NewKey(s.namespace, "wallet_queue", shard)
}

func (s *Store) setPending(w *as.WritePolicy, id string, add bool) error {
	key, err := s.queueKey(int(id[0]) % shards)
	if err != nil {
		return err
	}
	op := as.MapRemoveByKeyOp(entries, id, as.MapReturnType.NONE)
	if add {
		op = as.MapPutOp(ordered, entries, id, 1)
	}
	_, err = s.client.Operate(w, key, op)
	return err
}

// Pending reads the durable index after a worker restart. A listed transaction
// still has to pass ClaimForBroadcast immediately before posting.
func (s *Store) Pending(ctx context.Context) ([]string, error) {
	var ids []string
	for shard := range shards {
		key, err := s.queueKey(shard)
		if err != nil {
			return nil, err
		}
		ids, err = appendPendingPages(ids, func(lower string) ([]any, error) {
			if cerr := ctx.Err(); cerr != nil {
				return nil, cerr
			}
			op := as.MapGetByKeyRelativeIndexRangeCountOp(entries, lower, 0, pendingPageSize, as.MapReturnType.KEY)
			record, ae := s.client.Operate(nil, key, op)
			if ae != nil {
				if ae.Matches(types.KEY_NOT_FOUND_ERROR) {
					return nil, nil
				}
				return nil, ae
			}
			page, ok := record.Bins[entries].([]any)
			if !ok {
				return nil, fmt.Errorf("invalid pending index %T", record.Bins[entries])
			}
			return page, nil
		})
		if err != nil {
			return nil, err
		}
	}
	return ids, nil
}

const pendingPageSize = 128

func appendPendingPages(ids []string, read func(lower string) ([]any, error)) ([]string, error) {
	lower := ""
	for {
		page, err := read(lower)
		if err != nil {
			return nil, err
		}
		for _, item := range page {
			id, ok := item.(string)
			if !ok {
				return nil, errors.New("invalid pending transaction ID")
			}
			ids = append(ids, id)
		}
		if len(page) < pendingPageSize {
			return ids, nil
		}
		// Fixed-length hex IDs have no proper prefixes in the map. Starting
		// past this exact key also works if the last item was acknowledged.
		lower = ids[len(ids)-1] + "!"
	}
}

// QueueSigned persists a signed transaction after the caller's wallet and
// script checks. No network post takes place inside this operation.
func (s *Store) QueueSigned(ctx context.Context, user int, ref string, raw []byte) (string, error) {
	tx, ferr := transaction.NewTransactionFromBytes(raw)
	if ferr != nil {
		return "", ferr
	}
	id := tx.TxID().String()
	knownKey, ferr := s.knownKey(id)
	if ferr != nil {
		return "", ferr
	}
	o := owner{user, ref}
	ferr = s.transact(ctx, func(w *as.WritePolicy) (*as.Key, error) {
		key, a, err := s.resolveAction(w, o)
		if err != nil {
			return nil, err
		}
		if a.Tx.TxID != nil && *a.Tx.TxID == id && (a.Tx.Status == wdk.TxStatusSending || a.Tx.Status == wdk.TxStatusUnproven) {
			return nil, nil
		}
		if a.Tx.Status != wdk.TxStatusUnsigned {
			return nil, fmt.Errorf("cannot queue %s action", a.Tx.Status)
		}
		inputs := make(map[wdk.OutPoint]bool, len(tx.Inputs))
		for _, input := range tx.Inputs {
			if input.SourceTXID == nil {
				return nil, errors.New("signed input has no source transaction")
			}
			outpoint := wdk.OutPoint{TxID: input.SourceTXID.String(), Vout: input.SourceTxOutIndex}
			if inputs[outpoint] {
				return nil, errors.New("duplicate signed input")
			}
			inputs[outpoint] = true
		}
		for _, id := range a.Tx.SpentOutputIDs {
			k, lerr := s.coinKey(user, id)
			if lerr != nil {
				return nil, lerr
			}
			var c coin
			ok, lerr := s.get(w.Txn, k, &c)
			if lerr != nil {
				return nil, lerr
			}
			if !ok || c.SpentBy != ref || !inputs[c.Source] {
				return nil, errors.New("signed transaction does not spend reserved input")
			}
		}
		if len(tx.Outputs) != len(a.Tx.Outputs) {
			return nil, errors.New("signed transaction output count differs from action")
		}
		for i, out := range a.Tx.Outputs {
			if uint64(out.Vout) >= uint64(len(tx.Outputs)) {
				return nil, fmt.Errorf("invalid action vout %d", out.Vout)
			}
			signed := tx.Outputs[out.Vout]
			sats, lerr := out.Satoshis.UInt64()
			if lerr != nil || signed.Satoshis != sats {
				return nil, fmt.Errorf("signed output %d value differs from action", out.Vout)
			}
			script := primitives.HexString(fmt.Sprintf("%x", signed.LockingScript.Bytes()))
			if out.LockingScript != nil && !strings.EqualFold(string(*out.LockingScript), string(script)) {
				return nil, fmt.Errorf("signed output %d script differs from action", out.Vout)
			}
			out.LockingScript = &script
			k, lerr := s.walletKey("wallet_outpoint", user, fmt.Sprintf("%s.%d", id, out.Vout))
			if lerr != nil {
				return nil, lerr
			}
			if lerr = s.put(w, k, a.OutputIDs[i], true); lerr != nil {
				return nil, lerr
			}
		}

		var known knownTx
		exists, err := s.get(w.Txn, knownKey, &known)
		if err != nil {
			return nil, err
		}
		if !exists {
			known = knownTx{Raw: raw, Status: wdk.ProvenTxStatusUnsent}
		}
		if !bytes.Equal(known.Raw, raw) {
			return nil, errors.New("signed transaction bytes differ")
		}
		tier := wdk.UTXOStatusSending
		a.Tx.Status = wdk.TxStatusSending
		switch known.Status { //nolint:exhaustive // default rejects every other status
		case wdk.ProvenTxStatusUnsent, wdk.ProvenTxStatusSending:
			if err = s.setPending(w, id, true); err != nil {
				return nil, err
			}
		case wdk.ProvenTxStatusUnmined:
			tier = wdk.UTXOStatusUnproven
			a.Tx.Status = wdk.TxStatusUnproven
		default:
			return nil, fmt.Errorf("cannot queue known transaction in %s", known.Status)
		}
		known.Owners = append(known.Owners, o)
		if err = s.put(w, knownKey, known, !exists); err != nil {
			return nil, err
		}
		a.Tx.TxID = &id
		if err = s.advanceOutputs(w, a, tier); err != nil {
			return nil, err
		}
		return key, s.put(w, key, a, false)
	})
	return id, ferr
}

func (s *Store) advanceOutputs(w *as.WritePolicy, a action, tier wdk.UTXOStatus) error {
	for i, id := range a.OutputIDs {
		key, err := s.coinKey(a.Tx.UserID, id)
		if err != nil {
			return err
		}
		var c coin
		exists, err := s.get(w.Txn, key, &c)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("action output %d is missing", id)
		}
		if c.Status == tier {
			continue
		}
		available := c.SpentBy == "" && c.Basket != "" && c.Satoshis > 0
		if available && c.Status != "" {
			if err = s.index(w, c, false); err != nil {
				return err
			}
		}
		c.Status = tier
		if a.Tx.TxID != nil {
			c.Source = wdk.OutPoint{TxID: *a.Tx.TxID, Vout: a.Tx.Outputs[i].Vout}
		}
		if err = s.put(w, key, c, false); err != nil {
			return err
		}
		if available && tier != "" {
			if err = s.index(w, c, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// ClaimForBroadcast moves the known transaction id from unsent or sending to
// sending and returns its signed bytes for the post. It returns nil bytes and
// no error when the transaction is missing or in any other status, and the
// caller must not post it then. A sending record remains eligible for crash
// recovery. Network posting is at-least-once by Bitcoin txid. A claim prevents
// a subsequent abort from releasing inputs for a transaction that may have
// reached the network.
func (s *Store) ClaimForBroadcast(ctx context.Context, id string) ([]byte, error) {
	key, ferr := s.knownKey(id)
	if ferr != nil {
		return nil, ferr
	}
	var raw []byte
	ferr = s.transact(ctx, func(w *as.WritePolicy) (*as.Key, error) {
		var k knownTx
		ok, err := s.get(w.Txn, key, &k)
		if err != nil || !ok {
			return nil, err
		}
		if k.Status != wdk.ProvenTxStatusUnsent && k.Status != wdk.ProvenTxStatusSending {
			return nil, nil
		}
		k.Status = wdk.ProvenTxStatusSending
		raw = k.Raw
		return key, s.put(w, key, k, false)
	})
	if ferr != nil {
		return nil, ferr
	}
	return raw, nil
}

// ApplyAccepted records network acceptance of the claimed transaction id. It
// moves every owning action still in sending to unproven, re-indexes their
// available change at the unproven tier, marks the known transaction unmined
// and removes it from the pending queue. It does nothing when the known
// transaction is missing or not in sending.
func (s *Store) ApplyAccepted(ctx context.Context, id string) error {
	key, ferr := s.knownKey(id)
	if ferr != nil {
		return ferr
	}
	return s.transact(ctx, func(w *as.WritePolicy) (*as.Key, error) {
		var k knownTx
		ok, err := s.get(w.Txn, key, &k)
		if err != nil || !ok || k.Status != wdk.ProvenTxStatusSending {
			return nil, err
		}
		for _, o := range k.Owners {
			actionKey, a, lerr := s.resolveAction(w, o)
			if lerr != nil {
				return nil, lerr
			}
			if a.Tx.Status != wdk.TxStatusSending {
				continue
			}
			a.Tx.Status = wdk.TxStatusUnproven
			if lerr = s.advanceOutputs(w, a, wdk.UTXOStatusUnproven); lerr != nil {
				return nil, lerr
			}
			if lerr = s.put(w, actionKey, a, false); lerr != nil {
				return nil, lerr
			}
		}
		k.Status = wdk.ProvenTxStatusUnmined
		if err = s.setPending(w, id, false); err != nil {
			return nil, err
		}
		return key, s.put(w, key, k, false)
	})
}

// Abort cancels the unsigned outgoing action ref owned by user. It releases
// the action's inputs and returns indexed ones to the funding index at their
// current tier. It fails with wdk.ErrNotAbortableAction once the action was
// signed, and with an error when one of its outputs already has a spend.
func (s *Store) Abort(ctx context.Context, user int, ref string) error {
	o := owner{user, ref}
	return s.transact(ctx, func(w *as.WritePolicy) (*as.Key, error) {
		key, a, err := s.resolveAction(w, o)
		if err != nil {
			return nil, err
		}
		// This write prototype creates unsigned actions and moves them directly
		// to sending. The SQL provider allows abort only before that handoff.
		if !a.Tx.IsOutgoing || a.Tx.Status != wdk.TxStatusUnsigned {
			return nil, fmt.Errorf("%w: action status %s", wdk.ErrNotAbortableAction, a.Tx.Status)
		}

		for _, id := range a.OutputIDs {
			ck, lerr := s.coinKey(user, id)
			if lerr != nil {
				return nil, lerr
			}
			var c coin
			ok, lerr := s.get(w.Txn, ck, &c)
			if lerr != nil {
				return nil, lerr
			}
			if !ok || c.SpentBy != "" {
				return nil, errors.New("created output is missing or has a dependent spend")
			}
		}
		if err = s.advanceOutputs(w, a, ""); err != nil {
			return nil, err
		}
		inputs := slices.Concat(a.Tx.SpentOutputIDs, a.Tx.ReservedOutputIDs)
		slices.Sort(inputs)
		for _, id := range slices.Compact(inputs) {
			ck, lerr := s.coinKey(user, id)
			if lerr != nil {
				return nil, lerr
			}
			var c coin
			ok, lerr := s.get(w.Txn, ck, &c)
			if lerr != nil {
				return nil, lerr
			}
			if !ok || c.SpentBy != ref {
				return nil, fmt.Errorf("input %d claim changed", id)
			}
			c.SpentBy = ""
			if lerr = s.put(w, ck, c, false); lerr != nil {
				return nil, lerr
			}
			if c.Basket != "" && c.Status != "" {
				if lerr = s.index(w, c, true); lerr != nil {
					return nil, lerr
				}
			}
		}
		a.Tx.Status = wdk.TxStatusAborted
		return key, s.put(w, key, a, false)
	})
}
