package actions

import (
	"context"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// mainChainRoot computes the merkle root of a provider's proof for txID and checks it against
// the main chain at the proof's height. A provider may keep reporting a proof from a block that
// lost a reorg; such a proof is internally consistent, so only the chain can tell it apart.
// It returns the computed root, whether it is on the main chain, and an error when the check
// could not be made (the caller must then not store the proof).
func mainChainRoot(ctx context.Context, services wdk.Services, txID string, result *wdk.MerklePathResult) (root string, onMainChain bool, err error) {
	root, err = result.MerklePath.ComputeRootHex(&txID)
	if err != nil {
		return "", false, fmt.Errorf("failed to compute merkle root of the proof for tx %s: %w", txID, err)
	}

	rootHash, err := chainhash.NewHashFromHex(root)
	if err != nil {
		return "", false, fmt.Errorf("failed to parse computed merkle root %s for tx %s: %w", root, txID, err)
	}

	onMainChain, err = services.IsValidRootForHeight(ctx, rootHash, result.MerklePath.BlockHeight)
	if err != nil {
		return "", false, fmt.Errorf("failed to check merkle root %s at height %d for tx %s: %w", root, result.MerklePath.BlockHeight, txID, err)
	}

	return root, onMainChain, nil
}
