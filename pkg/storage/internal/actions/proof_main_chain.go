package actions

import (
	"context"
	"fmt"
	"strconv"
	"sync"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"golang.org/x/sync/singleflight"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// rootChecker answers whether a merkle root is on the main chain at a height.
// wdk.Services implements it, and so does rootChecks.
type rootChecker interface {
	IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error)
}

// mainChainHeader checks a provider's proof for txID against the main chain. A provider may keep
// reporting a proof from a block that lost a reorg; such a proof is internally consistent, so
// only the chain can tell it apart.
//
// It computes the merkle root from the path for txID and asks the chain about it at the path's
// height. The returned header carries what was checked (the path's height and the computed root)
// with the provider's block hash; a provider header whose height differs from the path's is an
// error, as on the SSE path. An error means the check could not be made, and the caller must not
// store the proof.
func mainChainHeader(ctx context.Context, chain rootChecker, txID string, result *wdk.MerklePathResult) (header *wdk.MerklePathBlockHeader, onMainChain bool, err error) {
	height := result.MerklePath.BlockHeight
	if result.BlockHeader.Height != height {
		return nil, false, fmt.Errorf("proof for tx %s: block header height %d does not match merkle path height %d", txID, result.BlockHeader.Height, height)
	}

	root, err := result.MerklePath.ComputeRootHex(&txID)
	if err != nil {
		return nil, false, fmt.Errorf("failed to compute merkle root of the proof for tx %s: %w", txID, err)
	}

	rootHash, err := chainhash.NewHashFromHex(root)
	if err != nil {
		return nil, false, fmt.Errorf("failed to parse computed merkle root %s for tx %s: %w", root, txID, err)
	}

	onMainChain, err = chain.IsValidRootForHeight(ctx, rootHash, height)
	if err != nil {
		return nil, false, fmt.Errorf("failed to check merkle root %s at height %d for tx %s: %w", root, height, txID, err)
	}

	return &wdk.MerklePathBlockHeader{Height: height, Hash: result.BlockHeader.Hash, MerkleRoot: root}, onMainChain, nil
}

// rootChecks remembers the chain's answers for the length of one check_for_proofs run. Every tx
// of a block has the same merkle root, so a run asks about each block once instead of once per
// tx; concurrent asks for the same root share one call. Answers, "no" included, are kept only
// for the run: the services cache only "yes" globally, because "no" may just mean a chain
// tracker that is behind the tip. Errors are not kept.
type rootChecks struct {
	chain rootChecker

	inflight singleflight.Group
	mu       sync.Mutex
	answers  map[string]bool
}

func newRootChecks(chain rootChecker) *rootChecks {
	return &rootChecks{chain: chain, answers: map[string]bool{}}
}

// IsValidRootForHeight implements rootChecker.
func (c *rootChecks) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	key := root.String() + ":" + strconv.FormatUint(uint64(height), 10)

	c.mu.Lock()
	answer, known := c.answers[key]
	c.mu.Unlock()
	if known {
		return answer, nil
	}

	value, err, _ := c.inflight.Do(key, func() (any, error) {
		valid, err := c.chain.IsValidRootForHeight(ctx, root, height)
		if err != nil {
			return false, err
		}
		c.mu.Lock()
		c.answers[key] = valid
		c.mu.Unlock()
		return valid, nil
	})
	if err != nil {
		return false, err //nolint:wrapcheck // the caller wraps it with the tx and root
	}
	valid, _ := value.(bool)
	return valid, nil
}
