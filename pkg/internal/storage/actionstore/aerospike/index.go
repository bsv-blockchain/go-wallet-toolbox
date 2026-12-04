// Package aerospike implements the experimental action writer on an Aerospike
// strong-consistency namespace. It is exercised independently of provider wiring.
package aerospike

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"

	as "github.com/bsv-blockchain/aerospike-client-go/v8"
	"github.com/bsv-blockchain/aerospike-client-go/v8/types"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/funder"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// Each ordered map indexes a wallet/basket/status shard by fixed-width
// (satoshis, output ID). A relative-index read bounds the network response.
// Four shards are a prototype parameter for the hot-wallet comparison.
const (
	shards  = 4
	entries = "coins"
)

var ordered = as.NewMapPolicy(as.MapOrder.KEY_ORDERED, as.MapWriteMode.UPDATE)

func position(sats uint64, id uint) string { return fmt.Sprintf("%016x%016x", sats, id) }

type coin struct {
	funder.Candidate

	UserID  int
	Basket  string
	Status  wdk.UTXOStatus
	SpentBy string
	Source  wdk.OutPoint
}

func (s *Store) bucket(user int, basket string, tier wdk.UTXOStatus, shard int) (*as.Key, error) {
	return as.NewKey(s.namespace, "wallet_funding", fmt.Sprintf("%d/%s/%d/%s", user, tier, shard, basket))
}

func (s *Store) index(w *as.WritePolicy, c coin, add bool) error {
	key, err := s.bucket(c.UserID, c.Basket, c.Status, int(c.OutputID%shards))
	if err != nil {
		return err
	}
	member := position(c.Satoshis, c.OutputID)
	op := as.MapRemoveByKeyOp(entries, member, as.MapReturnType.NONE)
	if add {
		op = as.MapPutOp(ordered, entries, member, int64(c.EstimatedInputSize)) //nolint:gosec // an input size is a few hundred bytes
	}
	_, err = s.client.Operate(w, key, op)
	return err
}

type discovery struct {
	*Store

	// Only coins actually selected for a successful funding pass are rechecked
	// at claim time. Other candidates may change while building the action.
	seen map[uint]coin
}

func (d discovery) page(ctx context.Context, key *as.Key, op *as.Operation) ([]funder.Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := as.NewWritePolicy(0, 0)
	p.ReadModeSC = as.ReadModeSCLinearize
	record, err := d.client.Operate(p, key, op)
	if err != nil {
		if err.Matches(types.KEY_NOT_FOUND_ERROR) {
			return nil, nil
		}
		return nil, err
	}
	pairs, ok := record.Bins[entries].([]as.MapPair)
	if !ok {
		return nil, fmt.Errorf("unexpected funding map result %T", record.Bins[entries])
	}
	coins := make([]funder.Candidate, 0, len(pairs))
	for _, pair := range pairs {
		key, ok := pair.Key.(string)
		size, valid := pair.Value.(int)
		if !ok || !valid {
			return nil, fmt.Errorf("invalid funding index entry")
		}
		c, e := parseEntry(key, size)
		if e != nil {
			return nil, e
		}
		coins = append(coins, c)
	}
	return coins, nil
}

// parseEntry is the inverse of position. Satoshi values are signed 64-bit
// everywhere else in the wallet, so a larger value is a corrupt index entry.
func parseEntry(key string, size int) (funder.Candidate, error) {
	if len(key) != 32 || size <= 0 {
		return funder.Candidate{}, fmt.Errorf("invalid funding index entry")
	}
	sats, err := strconv.ParseUint(key[:16], 16, 64)
	if err != nil {
		return funder.Candidate{}, err
	}
	if sats > math.MaxInt64 {
		return funder.Candidate{}, fmt.Errorf("funding index entry has %d satoshis", sats)
	}
	id, err := strconv.ParseUint(key[16:], 16, strconv.IntSize)
	if err != nil {
		return funder.Candidate{}, err
	}
	return funder.Candidate{OutputID: uint(id), Satoshis: sats, EstimatedInputSize: uint64(size)}, nil
}

func order(a, b funder.Candidate) int {
	if c := cmp.Compare(a.Satoshis, b.Satoshis); c != 0 {
		return c
	}
	return cmp.Compare(a.OutputID, b.OutputID)
}

func (d discovery) lookup(ctx context.Context, q wdk.BoundedUTXOQuery, target uint64, limit int, below bool) ([]funder.Candidate, error) {
	var candidates []funder.Candidate
	// Excluded IDs can occupy the closest slots in any shard. Asking for
	// limit plus their count preserves exact best fit without paging a shard.
	n := limit + len(q.ExcludedOutputIDs)
	offset := 0
	if below {
		offset = -n
	}
	for shard := range shards {
		key, err := d.bucket(q.UserID, q.BasketName, q.Status, shard)
		if err != nil {
			return nil, err
		}
		page, err := d.page(ctx, key, as.MapGetByKeyRelativeIndexRangeCountOp(entries, position(target, 0), offset, n, as.MapReturnType.KEY_VALUE))
		if err != nil {
			return nil, err
		}
		for _, c := range page {
			if (c.Satoshis < target) == below && !slices.Contains(q.ExcludedOutputIDs, c.OutputID) {
				candidates = append(candidates, c)
			}
		}
	}
	slices.SortFunc(candidates, order)
	if below {
		slices.Reverse(candidates)
	}
	candidates = candidates[:min(len(candidates), limit)]
	for _, c := range candidates {
		d.seen[c.OutputID] = coin{Candidate: c, UserID: q.UserID, Basket: q.BasketName, Status: q.Status}
	}
	return candidates, nil
}

func (d discovery) SmallestSufficient(ctx context.Context, q wdk.BoundedUTXOQuery, minSats uint64) (*funder.Candidate, error) {
	coins, err := d.lookup(ctx, q, minSats, 1, false)
	if err != nil || len(coins) == 0 {
		return nil, err
	}
	return &coins[0], nil
}

func (d discovery) LargestInsufficient(ctx context.Context, q wdk.BoundedUTXOQuery, maxSats uint64, limit int) ([]funder.Candidate, error) {
	return d.lookup(ctx, q, maxSats, limit, true)
}

func (d discovery) Sweep(ctx context.Context, args funder.FundArgs) ([]funder.Candidate, error) {
	tiers := []wdk.UTXOStatus{wdk.UTXOStatusMined, wdk.UTXOStatusUnproven}
	if args.IncludeSending {
		tiers = append(tiers, wdk.UTXOStatusSending)
	}
	var result []funder.Candidate
	for _, tier := range tiers {
		var coins []funder.Candidate
		for shard := range shards {
			key, err := d.bucket(args.UserID, args.Basket.Name, tier, shard)
			if err != nil {
				return nil, err
			}
			err = sweepPages(func(lower string) ([]funder.Candidate, error) {
				return d.page(ctx, key, as.MapGetByKeyRelativeIndexRangeCountOp(entries, lower, 0, sweepPageSize, as.MapReturnType.KEY_VALUE))
			}, func(c funder.Candidate) {
				if _, seen := d.seen[c.OutputID]; seen || slices.Contains(args.ForbiddenOutputIDs, c.OutputID) {
					return
				}
				d.seen[c.OutputID] = coin{Candidate: c, UserID: args.UserID, Basket: args.Basket.Name, Status: tier}
				coins = append(coins, c)
			})
			if err != nil {
				return nil, err
			}
		}
		slices.SortFunc(coins, order)
		result = append(result, coins...)
	}
	return result, nil
}

const sweepPageSize = 128

// sweepPages reads one funding shard in key order. The reads run outside the
// write transaction, so other writers can claim coins between pages. Each page
// starts after the last key returned rather than at an offset, so a removal
// cannot shift an unread coin into the range already read.
func sweepPages(read func(lower string) ([]funder.Candidate, error), visit func(funder.Candidate)) error {
	lower := ""
	for {
		page, err := read(lower)
		if err != nil {
			return err
		}
		for _, c := range page {
			visit(c)
		}
		if len(page) < sweepPageSize {
			return nil
		}
		// Keys are fixed-width hex, and '!' sorts below every hex digit.
		last := page[len(page)-1]
		lower = position(last.Satoshis, last.OutputID) + "!"
	}
}
