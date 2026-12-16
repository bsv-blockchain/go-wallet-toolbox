package chaintracksclient

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/bsv-blockchain/go-chaintracks/chaintracks"
	"github.com/bsv-blockchain/go-chaintracks/config"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	p2p "github.com/bsv-blockchain/go-teranode-p2p-client"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/metrics"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/tracing"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// Callbacks defines the callback functions for chaintracks events
type Callbacks struct {
	// OnTip is called when a new block tip is received
	OnTip func(*chaintracks.BlockHeader) error
	// OnReorg is called when a blockchain reorganization occurs
	OnReorg func(*chaintracks.ReorgEvent) error
}

// Adapter provides a wrapper around the chaintracks client with event subscription capabilities
type Adapter struct {
	logger    *slog.Logger
	p2pClient *p2p.Client

	ct        chaintracks.Chaintracks
	tipChan   <-chan *chaintracks.BlockHeader
	reorgChan <-chan *chaintracks.ReorgEvent

	// tipTimestamp is the block timestamp (unix seconds) of the latest tip; 0 while unknown.
	tipTimestamp atomic.Int64
}

// New creates a new chaintracks adapter with the given configuration and P2P client
func New(logger *slog.Logger, cfg *config.Config, opts ...Option) (*Adapter, error) {
	logger = logging.Child(logger, "chaintracks")

	adapter := &Adapter{
		logger: logger,
	}

	for _, opt := range opts {
		opt(adapter)
	}

	if adapter.ct == nil {
		if cfg == nil {
			return nil, fmt.Errorf("chaintracks config is nil")
		}
		ct, err := cfg.Initialize(context.Background(), "wallet-toolbox", adapter.p2pClient)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize chaintracks: %w", err)
		}
		adapter.ct = ct
	}

	return adapter, nil
}

// Start begins listening for chaintracks events and invokes the provided callbacks
func (a *Adapter) Start(ctx context.Context, cb Callbacks) error {
	a.subscribeToTipChan(ctx, cb.OnTip)
	a.subscribeToReorgChan(ctx, cb.OnReorg)

	metrics.InitChainCounters(ctx)
	if tip := a.ct.GetTip(ctx); tip != nil && tip.Header != nil {
		a.tipTimestamp.CompareAndSwap(0, int64(tip.Timestamp))
	}
	unregister, err := metrics.RegisterChainTipAgeGauge(a.tipAge)
	if err != nil {
		return fmt.Errorf("failed to register chain tip age gauge: %w", err)
	}
	context.AfterFunc(ctx, unregister)

	return nil
}

// tipAge reports the seconds since the latest tip's block timestamp, or ok=false while
// no tip is known. Miner clocks may run ahead, so a negative age is reported as 0.
func (a *Adapter) tipAge() (seconds int64, ok bool) {
	ts := a.tipTimestamp.Load()
	if ts == 0 {
		return 0, false
	}
	return max(0, time.Now().Unix()-ts), true
}

// subscribeToTipChan subscribes to new block tip events and processes them with the provided callback
func (a *Adapter) subscribeToTipChan(ctx context.Context, cb func(*chaintracks.BlockHeader) error) {
	if cb == nil {
		// TODO: warn for now but maybe we should error?
		a.logger.WarnContext(ctx, "onTip callback is nil, tipChan results will be ignored")
		return
	}
	a.tipChan = a.ct.Subscribe(ctx)
	go func() {
		for header := range a.tipChan {
			if header == nil {
				a.logger.WarnContext(ctx, "received nil chaintracks tip")
				continue
			}
			metrics.RecordChainTipHeight(ctx, header.Height)
			if header.Header != nil {
				a.tipTimestamp.Store(int64(header.Timestamp))
			}
			if err := cb(header); err != nil {
				a.logger.ErrorContext(ctx, "onTip callback failed",
					"height", header.Height,
					"hash", header.Hash.String(),
					"err", err)
			}
		}
	}()
}

// subscribeToReorgChan subscribes to blockchain reorganization events and processes them with the provided callback
func (a *Adapter) subscribeToReorgChan(ctx context.Context, cb func(*chaintracks.ReorgEvent) error) {
	if cb == nil {
		// TODO: warn for now but maybe we should error?
		a.logger.WarnContext(ctx, "onReorg callback is nil, reorgChan results will be ignored")
		return
	}

	a.reorgChan = a.ct.SubscribeReorg(ctx)
	go func() {
		for reorgEvent := range a.reorgChan {
			if reorgEvent == nil {
				a.logger.WarnContext(ctx, "received nil chaintracks reorg event")
				continue
			}
			// Record before the NewTip check: the reorg happened and Depth is valid
			// even when the event is incomplete and skipped below.
			metrics.RecordChainReorg(ctx, reorgEvent.Depth)
			if reorgEvent.NewTip == nil {
				a.logger.WarnContext(ctx, "received chaintracks reorg event without new tip",
					"depth", reorgEvent.Depth,
					"orphaned hashes", reorgEvent.OrphanedHashes)
				continue
			}
			if err := cb(reorgEvent); err != nil {
				a.logger.ErrorContext(ctx, "onReorg callback failed",
					"depth", reorgEvent.Depth,
					"new tip hash", reorgEvent.NewTip.Hash.String(),
					"orphaned hashes", reorgEvent.OrphanedHashes,
					"err", err)
			}
		}
	}()
}

// CurrentHeight returns the current blockchain height from chaintracks
func (a *Adapter) CurrentHeight(ctx context.Context) (_ uint32, err error) {
	ctx, span := tracing.StartTracing(ctx, "Chaintracks-CurrentHeight")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	ch, err := a.ct.CurrentHeight(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to find current height: %w", err)
	}

	return ch, nil
}

// IsValidRootForHeight checks if the given merkle root is valid for the specified block height
func (a *Adapter) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (_ bool, err error) {
	ctx, span := tracing.StartTracing(ctx, "Chaintracks-IsValidRootForHeight")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	isValid, err := a.ct.IsValidRootForHeight(ctx, root, height)
	if err != nil {
		return false, fmt.Errorf("failed to check valid root for height: %w", err)
	}

	return isValid, nil
}

// GetHeight returns the current blockchain height
func (a *Adapter) GetHeight(ctx context.Context) uint32 {
	ctx, span := tracing.StartTracing(ctx, "Chaintracks-GetHeight")
	defer func() {
		tracing.EndTracing(span, nil)
	}()
	return a.ct.GetHeight(ctx)
}

// GetTip returns the current chain tip
func (a *Adapter) GetTip(ctx context.Context) (_ *wdk.ChainBlockHeader, err error) {
	ctx, span := tracing.StartTracing(ctx, "Chaintracks-GetTip")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	tip := a.ct.GetTip(ctx)
	return convertBlockHeader(tip, "tip header")
}

// GetHeaderByHeight retrieves a block header by its height
func (a *Adapter) GetHeaderByHeight(ctx context.Context, height uint32) (_ *wdk.ChainBlockHeader, err error) {
	ctx, span := tracing.StartTracing(ctx, "Chaintracks-GetHeaderByHeight")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	header, err := a.ct.GetHeaderByHeight(ctx, height)
	if err != nil {
		return nil, fmt.Errorf("failed to get header by height %d: %w", height, err)
	}

	return convertBlockHeader(header, fmt.Sprintf("header at height %d", height))
}

// GetHeaderByHash retrieves a block header by its hash
func (a *Adapter) GetHeaderByHash(ctx context.Context, hash string) (_ *wdk.ChainBlockHeader, err error) {
	ctx, span := tracing.StartTracing(ctx, "Chaintracks-GetHeaderByHash")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	chainHash, err := chainhash.NewHashFromHex(hash)
	if err != nil {
		return nil, fmt.Errorf("failed to create chainhash from hash string: %s, err: %w", hash, err)
	}

	header, err := a.ct.GetHeaderByHash(ctx, chainHash)
	if err != nil {
		return nil, fmt.Errorf("failed to get header by hash %s: %w", hash, err)
	}

	return convertBlockHeader(header, fmt.Sprintf("header for hash %s", hash))
}

func convertBlockHeader(header *chaintracks.BlockHeader, description string) (*wdk.ChainBlockHeader, error) {
	if header == nil {
		return nil, fmt.Errorf("chaintracks returned no %s", description)
	}
	if header.Header == nil {
		return nil, fmt.Errorf("chaintracks returned %s without block header", description)
	}

	return &wdk.ChainBlockHeader{
		ChainBaseBlockHeader: wdk.ChainBaseBlockHeader{
			Version:      uint32(header.Version), //nolint:gosec // block header version is always small positive
			PreviousHash: header.PrevHash.String(),
			MerkleRoot:   header.MerkleRoot.String(),
			Time:         header.Timestamp,
			Bits:         header.Bits,
			Nonce:        header.Nonce,
		},
		Hash:   header.Hash.String(),
		Height: uint(header.Height),
	}, nil
}

// GetHeaders retrieves multiple headers starting from the given height
func (a *Adapter) GetHeaders(ctx context.Context, height, count uint32) (_ []*chaintracks.BlockHeader, err error) {
	ctx, span := tracing.StartTracing(ctx, "Chaintracks-GetHeaders")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	headers, err := a.ct.GetHeaders(ctx, height, count)
	if err != nil {
		return nil, fmt.Errorf("failed to get headers from height %d (count %d): %w", height, count, err)
	}

	return headers, nil
}

// GetNetwork returns the network name (mainnet, testnet, etc.)
func (a *Adapter) GetNetwork(ctx context.Context) (_ string, err error) {
	ctx, span := tracing.StartTracing(ctx, "Chaintracks-GetNetwork")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	network, err := a.ct.GetNetwork(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get network: %w", err)
	}

	return network, nil
}
