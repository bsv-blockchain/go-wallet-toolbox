package aerospike

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	as "github.com/bsv-blockchain/aerospike-client-go/v8"
	"github.com/bsv-blockchain/aerospike-client-go/v8/types"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/actionstore"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/funder"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/repo"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/txutils"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// Store is the experimental Writer and delayed-broadcast lifecycle on one
// Aerospike strong-consistency namespace. Every mutation runs in a multi-record
// transaction.
type Store struct {
	client    *as.Client
	namespace string
	policy    *funder.Policy
}

// New returns a Store that keeps its records in namespace, which must use
// strong consistency, and funds actions with policy.
func New(client *as.Client, namespace string, policy *funder.Policy) *Store {
	return &Store{client: client, namespace: namespace, policy: policy}
}

func (s *Store) walletKey(set string, user int, id string) (*as.Key, error) {
	return as.NewKey(s.namespace, set, fmt.Sprintf("%d/%s", user, id))
}

func (s *Store) get(tx *as.Txn, key *as.Key, value any) (bool, error) {
	p := as.NewPolicy()
	p.Txn = tx
	p.ReadModeSC = as.ReadModeSCLinearize
	record, err := s.client.Get(p, key, "data")
	if err != nil {
		if err.Matches(types.KEY_NOT_FOUND_ERROR) {
			return false, nil
		}
		return false, err
	}
	data, ok := record.Bins["data"].([]byte)
	if !ok {
		return false, fmt.Errorf("missing data in %s record", key.SetName())
	}
	return true, json.Unmarshal(data, value)
}

func (s *Store) put(w *as.WritePolicy, key *as.Key, value any, create bool) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	p := *w
	if create {
		p.RecordExistsAction = as.CREATE_ONLY
	}
	return s.client.Put(&p, key, as.BinMap{"data": data})
}

// transact commits the marker with the writes. If communication fails at
// commit, a linearizable read of this attempt's marker proves it committed.
// An unresolved commit is returned separately from retryable coin contention.
func (s *Store) transact(ctx context.Context, fn func(*as.WritePolicy) (*as.Key, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tx := as.NewTxn()
	w := as.NewWritePolicy(0, 0)
	w.Txn = tx
	marker, err := fn(w)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && marker != nil {
		err = s.client.Put(w, marker, as.BinMap{"attempt": tx.Id()})
	}
	if err != nil {
		_, abortErr := s.client.Abort(tx)
		return errors.Join(contention(err), abortErr)
	}
	return resolveCommit(tx, s.client.Commit, func(attempt int64) bool {
		if marker == nil {
			return false
		}
		p := as.NewPolicy()
		p.ReadModeSC = as.ReadModeSCLinearize
		r, err := s.client.Get(p, marker, "attempt")
		if err != nil {
			return false
		}
		id, ok := r.Bins["attempt"].(int)
		return ok && int64(id) == attempt
	})
}

func resolveCommit(tx *as.Txn, commit func(*as.Txn) (as.CommitStatus, as.Error), visible func(int64) bool) error {
	_, commitErr := commit(tx)
	if commitErr == nil || tx.State() == as.TxnStateCommitted {
		return nil
	}
	if !commitErr.IsInDoubt() && !tx.GetInDoubt() {
		return contention(commitErr)
	}
	// Commit on the same transaction can finish the original attempt. Starting
	// a fresh transaction here could claim a second group of inputs.
	_, retryErr := commit(tx)
	if retryErr == nil || tx.State() == as.TxnStateCommitted {
		return nil
	}
	if visible(tx.Id()) {
		return nil
	}
	// Never wrap a contention sentinel on an uncertain outcome.
	return fmt.Errorf("commit outcome unresolved for Aerospike transaction %d: %w", tx.Id(), retryErr)
}

func contention(err error) error {
	var verified *as.TxnError
	if errors.As(err, &verified) {
		for _, record := range verified.VerifyRecords {
			if record != nil && record.ResultCode == types.MRT_VERSION_MISMATCH {
				return fmt.Errorf("%w: %w", wdk.ErrUTXOContention, err)
			}
		}
	}
	var ae as.Error
	if errors.As(err, &ae) && ae.Matches(types.MRT_BLOCKED, types.MRT_VERSION_MISMATCH) {
		return fmt.Errorf("%w: %w", wdk.ErrUTXOContention, err)
	}
	return err
}

type action struct {
	Tx        entity.NewTx
	OutputIDs []uint
}

// Output IDs are deterministic across retries and are scoped by user in record
// keys. CREATE_ONLY on each new coin also detects a truncated hash collision.
func outputID(user int, ref string, vout uint32) uint {
	h := sha256.Sum256([]byte(fmt.Sprintf("%d/%d/%s", user, vout, ref)))
	return uint(binary.BigEndian.Uint64(h[:8]) >> 1)
}

// FundAndSave runs build in one multi-record transaction. Funding discovers
// candidates from the funding index outside the transaction. The commit then
// rechecks every claimed input, removes its index entry, marks it spent by the
// action, and creates the action and its output records. A changed or already
// spent input fails the attempt with wdk.ErrUTXOContention. An in-doubt commit
// is resolved before returning, and an unresolved one is not reported as
// contention.
func (s *Store) FundAndSave(ctx context.Context, build actionstore.Build) error {
	return s.transact(ctx, func(w *as.WritePolicy) (*as.Key, error) {
		var selected map[uint]coin
		tx, err := build(func(args funder.FundArgs) (*funder.Result, error) {
			d := discovery{s, make(map[uint]coin)}
			result, err := s.policy.Fund(ctx, args, d)
			if err == nil {
				selected = d.seen
			}
			return result, err
		})
		if err != nil {
			return nil, err
		}
		key, err := s.walletKey("wallet_action", tx.UserID, tx.Reference)
		if err != nil {
			return nil, err
		}
		// Process the union. Provided non-change outputs can be spent even
		// though they have no funding-index entry.
		ids := slices.Concat(tx.ReservedOutputIDs, tx.SpentOutputIDs)
		slices.Sort(ids)
		for _, id := range slices.Compact(ids) {
			if err = s.claim(w, tx, id, selected); err != nil {
				return nil, err
			}
		}
		a := action{Tx: *tx}
		for _, out := range tx.Outputs {
			id := outputID(tx.UserID, tx.Reference, out.Vout)
			ck, err := s.coinKey(tx.UserID, id)
			if err != nil {
				return nil, err
			}
			c, err := newCoin(tx.UserID, id, out)
			if err != nil {
				return nil, err
			}
			if err = s.put(w, ck, c, true); err != nil {
				return nil, err
			}
			a.OutputIDs = append(a.OutputIDs, id)
		}
		return key, s.put(w, key, a, true)
	})
}

func (s *Store) coinKey(user int, id uint) (*as.Key, error) {
	return s.walletKey("wallet_coin", user, strconv.FormatUint(uint64(id), 10))
}

func (s *Store) claim(w *as.WritePolicy, tx *entity.NewTx, id uint, selected map[uint]coin) error {
	key, err := s.coinKey(tx.UserID, id)
	if err != nil {
		return err
	}
	var c coin
	ok, err := s.get(w.Txn, key, &c)
	if err != nil {
		return err
	}
	expected, automatic := selected[id]
	if !ok || c.UserID != tx.UserID || c.OutputID != id || c.SpentBy != "" || c.Status == wdk.UTXOStatusUnknown {
		if automatic || slices.Contains(tx.ReservedOutputIDs, id) {
			return wdk.ErrUTXOContention
		}
		return repo.ErrProvidedInputConflict
	}
	if automatic && (c.Candidate != expected.Candidate || c.Basket != expected.Basket || c.Status != expected.Status) {
		return wdk.ErrUTXOContention
	}
	if c.Basket != "" && c.Status != "" {
		if err = s.index(w, c, false); err != nil {
			return err
		}
	}
	c.SpentBy = tx.Reference
	return s.put(w, key, c, false)
}

// SeedMined installs one independent wallet output and its discovery entry.
func (s *Store) SeedMined(ctx context.Context, user int, basket string, source wdk.OutPoint, input funder.Candidate) error {
	return s.transact(ctx, func(w *as.WritePolicy) (*as.Key, error) {
		key, err := s.coinKey(user, input.OutputID)
		if err != nil {
			return nil, err
		}
		outpoint, err := s.walletKey("wallet_outpoint", user, source.String())
		if err != nil {
			return nil, err
		}
		if err = s.put(w, outpoint, input.OutputID, true); err != nil {
			return nil, err
		}
		c := coin{Source: source, Candidate: input, UserID: user, Basket: basket, Status: wdk.UTXOStatusMined}
		if err = s.put(w, key, c, true); err != nil {
			return nil, err
		}
		return key, s.index(w, c, true)
	})
}

// ActionStatus reads the status of the action ref owned by user. The boolean
// is false when no such action exists.
func (s *Store) ActionStatus(user int, ref string) (wdk.TxStatus, bool, error) {
	key, err := s.walletKey("wallet_action", user, ref)
	if err != nil {
		return "", false, err
	}
	var a action
	ok, err := s.get(nil, key, &a)
	return a.Tx.Status, ok, err
}

var _ actionstore.Writer = (*Store)(nil)

// newCoin builds the coin record for one output of a new action. Only change
// is indexed for funding, so only change gets an input size. Caller and
// commission outputs are typed custom and txutils panics when sizing those.
func newCoin(userID int, id uint, out *entity.NewOutput) (coin, error) {
	sats, err := out.Satoshis.UInt64()
	if err != nil {
		return coin{}, err
	}
	c := coin{UserID: userID, Candidate: funder.Candidate{OutputID: id, Satoshis: sats}}
	if out.Change && out.BasketName != nil {
		c.Basket = *out.BasketName
		c.EstimatedInputSize = txutils.EstimatedInputSizeByType(out.Type)
	}
	return c, nil
}
