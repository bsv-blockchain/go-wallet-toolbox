package services

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	goslices "slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-chaintracks/chaintracks"
	ctConfig "github.com/bsv-blockchain/go-chaintracks/config"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/go-softwarelab/common/pkg/slices"
	"github.com/go-softwarelab/common/pkg/to"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/cachestore"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/metrics"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/txutils"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/chaintracksclient"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/arc"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/arcade"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/bhs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/bitails"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/circuitbreaker"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/httpx"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/servicequeue"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/whatsonchain"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/tracing"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// WalletServices is a struct that contains services used by a wallet
type WalletServices struct {
	logger *slog.Logger
	chain  defs.BSVNetwork
	config *defs.WalletServices

	// arcade is the primary broadcaster (nil when disabled); broadcastRouter
	// routes broadcasts through it with circuit-breaker failover.
	arcade          *arcade.Service
	broadcastRouter *broadcastRouter

	callHistory *servicequeue.CallHistory

	rawTxServices  servicequeue.Queue1[string, *wdk.RawTxResult]
	postEFServices servicequeue.Queue2[string, string, *wdk.PostedTxID]
	// postEFBatchServices are the PostEFBatch implementations, called once per PostFromBEEF.
	postEFBatchServices servicequeue.BatchQueue[EFTransaction, *wdk.PostedTxID]
	// postEFOrder ranks the services of both PostEF queues by name, in registration order:
	// their results are reported in that order.
	postEFOrder map[string]int

	postTXServices servicequeue.Queue1[[]byte, *wdk.PostedTxID]

	merklePathServices           servicequeue.Queue1[string, *wdk.MerklePathResult]
	findChainTipHeaderServices   servicequeue.Queue[*wdk.ChainBlockHeader]
	isValidRootForHeightServices servicequeue.Queue2[*chainhash.Hash, uint32, bool]
	currentHeightServices        servicequeue.Queue[uint32]
	getScriptHashHistoryServices servicequeue.Queue1[string, *wdk.ScriptHistoryResult]
	chainHeaderByHeightServices  servicequeue.Queue1[uint32, *wdk.ChainBlockHeader]
	hashToHeaderServices         servicequeue.Queue1[string, *wdk.ChainBlockHeader]
	getUtxoStatusServices        servicequeue.Queue2[string, *transaction.Outpoint, *wdk.UtxoStatusResult]
	isUtxoServices               servicequeue.Queue2[string, *transaction.Outpoint, bool]
	getStatusForTxIDsServices    servicequeue.Queue1[[]string, *wdk.GetStatusForTxIDsResult]
	bsvExchangeRateServices      servicequeue.Queue[float64]

	// chaintracks integration
	chaintracks    *chaintracksclient.Adapter
	reorgBroadcast *reorgBroadcaster
	tipBroadcast   *tipBroadcaster

	// validRoots caches positive IsValidRootForHeight answers.
	validRoots cachestore.Store
}

// validRootTTL bounds how long a confirmed root is trusted without asking again. It is what
// limits staleness on providers without a reorg feed; with chaintracks the cache is also
// purged on every reorg.
const validRootTTL = time.Hour

func validRootKey(root *chainhash.Hash, height uint32) string {
	return strconv.FormatUint(uint64(height), 10) + ":" + root.String()
}

// New will return a new WalletServices
func New(logger *slog.Logger, config defs.WalletServices, opts ...func(*Options)) *WalletServices {
	options := to.OptionsWithDefault(Options{
		RestyClientFactory: httpx.NewRestyClientFactory(),
	}, opts...)

	if err := config.Chain.Validate(); err != nil {
		panic(fmt.Errorf("invalid chain %q: %w", config.Chain, err))
	}

	var predefined []Named[Implementation]

	// NOTE: when Arcade is enabled, predefined broadcasters (ARC, WoC, Bitails) are NOT
	// registered in the PostEF/PostTX queues - broadcasting goes through the broadcastRouter
	// (Arcade primary, circuit-breaker failover) and the queues remain for custom
	// implementations only. When Arcade is disabled (e.g. testnet), the legacy
	// broadcast-to-all queue path keeps the predefined broadcasters.
	var arcService *arc.Service
	if config.ArcConfig.Enabled {
		arcService = arc.New(logger, options.RestyClientFactory.New(), config.ArcConfig)
		arcImpl := Implementation{
			MerklePath: arcService.MerklePath,
		}
		if !config.Arcade.Enabled && !config.ArcConfig.DisableBroadcast {
			arcImpl.PostEF = arcService.PostEF
		}
		predefined = append(predefined, Named[Implementation]{
			Name: arc.ServiceName,
			Item: arcImpl,
		})
	}

	// GorillaPool ARC is a broadcast-only failover target: it is deliberately NOT added
	// to the predefined implementations (e.g. its MerklePath does not join the queues).
	var arcGorillaPoolService *arc.Service
	if config.ArcGorillaPoolConfig.Enabled && !config.ArcGorillaPoolConfig.DisableBroadcast {
		arcGorillaPoolService = arc.NewNamed(defs.ArcGorillaPoolServiceName, logger, options.RestyClientFactory.New(), config.ArcGorillaPoolConfig)
	}

	if config.BHS.Enabled {
		bhsService := bhs.New(options.RestyClientFactory.New(), logger, config.Chain, config.BHS)
		predefined = append(predefined, Named[Implementation]{
			Name: bhs.ServiceName,
			Item: Implementation{
				FindChainTipHeader:   bhsService.FindChainTipHeader,
				IsValidRootForHeight: bhsService.IsValidRootForHeight,
				CurrentHeight:        bhsService.CurrentHeight,
				ChainHeaderByHeight:  bhsService.ChainHeaderByHeight,
			},
		})
	}

	var wocService *whatsonchain.WhatsOnChain
	if config.WhatsOnChain.Enabled {
		// Default WoC to the shared factory's HTTP client so it inherits the
		// OpenTelemetry-wrapped, connection-pooled transport that every other
		// service uses (falling back to http.DefaultTransport would drop tracing
		// and cap idle connections at 2/host). An explicit WhatsOnChainHTTPClient
		// still wins, matching WithRestyClient/WithWhatsOnChainHTTPClient.
		wocHTTPClient := options.WhatsOnChainHTTPClient
		if wocHTTPClient == nil {
			wocHTTPClient = options.RestyClientFactory.New().GetClient()
		}
		wocService = whatsonchain.New(logger, config.Chain, config.WhatsOnChain, whatsonchain.WithHTTPClient(wocHTTPClient))
		wocImpl := Implementation{
			RawTx:                wocService.RawTx,
			MerklePath:           wocService.MerklePath,
			FindChainTipHeader:   wocService.FindChainTipHeader,
			IsValidRootForHeight: wocService.IsValidRootForHeight,
			CurrentHeight:        wocService.CurrentHeight,
			GetScriptHashHistory: wocService.GetScriptHashHistory,
			HashToHeader:         wocService.HashToHeader,
			ChainHeaderByHeight:  wocService.ChainHeaderByHeight,
			GetStatusForTxIDs:    wocService.GetStatusForTxIDs,
			GetUtxoStatus:        wocService.GetUtxoStatus,
			IsUtxo:               wocService.IsUtxo,
			BsvExchangeRate:      wocService.UpdateBsvExchangeRate,
		}
		if !config.Arcade.Enabled && !config.WhatsOnChain.DisableBroadcast {
			wocImpl.PostTX = wocService.PostTX
		}
		predefined = append(predefined, Named[Implementation]{
			Name: whatsonchain.ServiceName,
			Item: wocImpl,
		})
	}

	var bitailsService *bitails.Bitails
	if config.Bitails.Enabled {
		bitailsService = bitails.New(options.RestyClientFactory.New(), logger, config.Chain, config.Bitails)
		bitailsImpl := Implementation{
			RawTx:                bitailsService.RawTx,
			MerklePath:           bitailsService.MerklePath,
			FindChainTipHeader:   bitailsService.FindChainTipHeader,
			IsValidRootForHeight: bitailsService.IsValidRootForHeight,
			CurrentHeight:        bitailsService.CurrentHeight,
			GetScriptHashHistory: bitailsService.GetScriptHashHistory,
			HashToHeader:         bitailsService.HashToHeader,
			ChainHeaderByHeight:  bitailsService.ChainHeaderByHeight,
			GetStatusForTxIDs:    bitailsService.GetStatusForTxIDs,
		}
		if !config.Arcade.Enabled && !config.Bitails.DisableBroadcast {
			bitailsImpl.PostTX = bitailsService.PostTX
		}
		predefined = append(predefined, Named[Implementation]{
			Name: bitails.ServiceName,
			Item: bitailsImpl,
		})
	}

	// Arcade is the sole default broadcast path; the other broadcasters act as
	// failovers behind a circuit breaker.
	//
	// Proof acquisition preference when Arcade is enabled:
	//  1. Preferred: SSE /events push (monitor BroadcastStatusEvents) — no polling.
	//  2. Fallback: MerklePath poll queue, with Arcade GET /tx/{txid} first so
	//     status sync / check_for_proofs still works if the SSE client dies.
	//     Then classic ARC → WhatsOnChain → Bitails.
	var arcadeService *arcade.Service
	var router *broadcastRouter
	if config.Arcade.Enabled {
		arcadeService = arcade.New(logger, options.RestyClientFactory.New(), config.Arcade)
		// Fallback poll order only: first among pull providers, not the preferred path.
		// GetStatusForTxIDs (GET /tx/{txid}) makes status sync work on networks
		// where Arcade is the only reachable service (private TSTN has no
		// WhatsOnChain/Bitails, which previously left the status queue empty:
		// "failed to get status for txIDs: no services registered").
		predefined = append([]Named[Implementation]{{
			Name: arcade.ServiceName,
			Item: Implementation{
				MerklePath:        arcadeService.MerklePath,
				GetStatusForTxIDs: arcadeService.GetStatusForTxIDs,
			},
		}}, predefined...)
		breaker := circuitbreaker.New(logger, circuitbreaker.Config{
			FailureThreshold: config.Arcade.CircuitBreaker.FailureThreshold,
			ProbeInterval:    time.Duration(config.Arcade.CircuitBreaker.HealthProbeIntervalSeconds) * time.Second, //nolint:gosec // G115: safe; probe intervals are small values validated by config
			Probe:            arcadeService.Healthy,
		})
		router = newBroadcastRouter(
			logger, breaker, arcadeService,
			unlessBroadcastDisabled(arcService, config.ArcConfig.DisableBroadcast),
			arcGorillaPoolService,
			unlessBroadcastDisabled(wocService, config.WhatsOnChain.DisableBroadcast),
			unlessBroadcastDisabled(bitailsService, config.Bitails.DisableBroadcast),
		)
	}

	var chaintracksAdapter *chaintracksclient.Adapter
	var reorgBroadcast *reorgBroadcaster
	var tipBroadcast *tipBroadcaster

	if config.ChaintracksClient.Enabled {
		if options.chaintracksAdapter != nil {
			// Use injected adapter (mostly for testing)
			chaintracksAdapter = options.chaintracksAdapter
		} else {
			// Create adapter from config
			ctCfg := &ctConfig.Config{
				Mode: ctConfig.ModeRemote,
				URL:  config.ChaintracksClient.RemoteURL,
			}

			if config.ChaintracksClient.Mode == defs.ChaintracksClientModeEmbedded {
				ctCfg.Mode = ctConfig.ModeEmbedded
				ctCfg.BootstrapURL = config.ChaintracksClient.BootstrapURL
				ctCfg.BootstrapMode = ctConfig.BootstrapMode(config.ChaintracksClient.BootstrapMode)
				ctCfg.StoragePath = config.ChaintracksClient.StoragePath
				ctCfg.P2P.Network = config.ChaintracksClient.P2PNetwork
				ctCfg.P2P.StoragePath = config.ChaintracksClient.P2PStoragePath
			}

			// NOTE: when added Arcade we can add here P2P initialization if required
			adapter, err := chaintracksclient.New(logger, ctCfg)
			if err != nil {
				panic(fmt.Errorf("failed to initialize chaintracks: %w", err))
			}

			chaintracksAdapter = adapter
		}

		reorgBroadcast = newReorgBroadcaster(logger)
		tipBroadcast = newTipBroadcaster(logger)
	}

	// Register chaintracks implementation if adapter is available
	if chaintracksAdapter != nil {
		predefined = append([]Named[Implementation]{{
			Name: defs.ChaintracksServiceName,
			Item: Implementation{
				CurrentHeight:        chaintracksAdapter.CurrentHeight,
				ChainHeaderByHeight:  chaintracksAdapter.GetHeaderByHeight,
				HashToHeader:         chaintracksAdapter.GetHeaderByHash,
				FindChainTipHeader:   chaintracksAdapter.GetTip,
				IsValidRootForHeight: chaintracksAdapter.IsValidRootForHeight,
			},
		}}, predefined...)
	}

	allImplementations := append(options.customImplementations, predefined...)

	postEFFuncs, postEFBatchFuncs, postEFRanks := postEFMethods(allImplementations, options.PostEFMethodsModifier)
	callHistory := servicequeue.NewCallHistory()
	if router != nil {
		router.history = callHistory
	}

	walletServices := &WalletServices{
		chain:  config.Chain,
		config: &config,
		logger: logger,

		arcade:          arcadeService,
		broadcastRouter: router,
		callHistory:     callHistory,

		rawTxServices: servicequeue.NewQueue1(
			logger,
			callHistory,
			"RawTx",
			namedFuncsToServices1(
				applyModifierIfExists(options.RawTxMethodsModifier,
					collectSingleMethodImplementations(allImplementations, func(it Implementation) RawTxFunc {
						return it.RawTx
					})),
			)...,
		),

		postEFServices: servicequeue.NewQueue2(
			logger,
			callHistory,
			"PostEF",
			namedFuncsToServices2(postEFFuncs)...,
		),
		postEFBatchServices: servicequeue.NewBatchQueue(
			logger,
			callHistory,
			"PostEF",
			slices.Map(postEFBatchFuncs, func(it Named[PostEFBatchFunc]) *servicequeue.BatchService[EFTransaction, *wdk.PostedTxID] {
				return servicequeue.NewBatchService(it.Name, it.Item)
			})...,
		),
		postEFOrder: postEFRanks,

		postTXServices: servicequeue.NewQueue1(
			logger,
			callHistory,
			"PostTX",
			namedFuncsToServices1(
				applyModifierIfExists(options.PostTXMethodsModifier,
					collectSingleMethodImplementations(allImplementations, func(it Implementation) PostTXFunc {
						return it.PostTX
					})),
			)...,
		),

		merklePathServices: servicequeue.NewQueue1(
			logger,
			callHistory,
			"MerklePath",
			namedFuncsToServices1(
				applyModifierIfExists(options.MerklePathMethodsModifier,
					collectSingleMethodImplementations(allImplementations, func(it Implementation) MerklePathFunc {
						return it.MerklePath
					})),
			)...,
		),

		findChainTipHeaderServices: servicequeue.NewQueue(
			logger,
			callHistory,
			"FindChainTipHeader",
			namedFuncsToServices(
				applyModifierIfExists(options.FindChainTipHeaderModifier,
					collectSingleMethodImplementations(allImplementations, func(it Implementation) FindChainTipHeaderFunc {
						return it.FindChainTipHeader
					})),
			)...,
		),

		isValidRootForHeightServices: servicequeue.NewQueue2(
			logger,
			callHistory,
			"IsValidRootForHeight",
			namedFuncsToServices2(
				applyModifierIfExists(options.IsValidRootForHeightModifier,
					collectSingleMethodImplementations(allImplementations, func(it Implementation) IsValidRootForHeightFunc {
						return it.IsValidRootForHeight
					})),
			)...,
		),

		currentHeightServices: servicequeue.NewQueue(
			logger,
			callHistory,
			"CurrentHeight",
			namedFuncsToServices(
				applyModifierIfExists(options.CurrentHeightModifier,
					collectSingleMethodImplementations(allImplementations, func(it Implementation) CurrentHeightFunc {
						return it.CurrentHeight
					})),
			)...,
		),

		getScriptHashHistoryServices: servicequeue.NewQueue1(
			logger,
			callHistory,
			"GetScriptHashHistory",
			namedFuncsToServices1(
				applyModifierIfExists(options.GetScriptHashHistoryModifier,
					collectSingleMethodImplementations(allImplementations, func(it Implementation) GetScriptHashHistoryFunc {
						return it.GetScriptHashHistory
					})),
			)...,
		),

		hashToHeaderServices: servicequeue.NewQueue1(
			logger,
			callHistory,
			"HashToHeader",
			namedFuncsToServices1(
				applyModifierIfExists(options.HashToHeaderModifier,
					collectSingleMethodImplementations(allImplementations, func(it Implementation) HashToHeaderFunc {
						return it.HashToHeader
					})),
			)...,
		),

		chainHeaderByHeightServices: servicequeue.NewQueue1(
			logger,
			callHistory,
			"ChainHeaderByHeight",
			namedFuncsToServices1(
				applyModifierIfExists(options.ChainHeaderByHeightModifier,
					collectSingleMethodImplementations(allImplementations, func(it Implementation) ChainHeaderByHeightFunc {
						return it.ChainHeaderByHeight
					})),
			)...,
		),

		getStatusForTxIDsServices: servicequeue.NewQueue1(
			logger,
			callHistory,
			"GetStatusForTxIDs",
			namedFuncsToServices1(
				applyModifierIfExists(options.GetStatusForTxIDsModifier,
					collectSingleMethodImplementations(allImplementations, func(it Implementation) GetStatusForTxIDsFunc {
						return it.GetStatusForTxIDs
					})),
			)...,
		),

		getUtxoStatusServices: servicequeue.NewQueue2(
			logger,
			callHistory,
			"GetUtxoStatus",
			namedFuncsToServices2(
				applyModifierIfExists(options.GetUtxoStatusModifier,
					collectSingleMethodImplementations(allImplementations, func(it Implementation) GetUtxoStatusFunc {
						return it.GetUtxoStatus
					})),
			)...,
		),

		isUtxoServices: servicequeue.NewQueue2(
			logger,
			callHistory,
			"IsUtxo",
			namedFuncsToServices2(
				applyModifierIfExists(options.IsUtxoModifier,
					collectSingleMethodImplementations(allImplementations, func(it Implementation) IsUtxo {
						return it.IsUtxo
					})),
			)...,
		),

		bsvExchangeRateServices: servicequeue.NewQueue(
			logger,
			callHistory,
			"BsvExchangeRate",
			namedFuncsToServices(
				applyModifierIfExists(options.BsvExchangeRateModifier,
					collectSingleMethodImplementations(allImplementations, func(it Implementation) BsvExchangeRateFunc {
						return it.BsvExchangeRate
					})),
			)...,
		),

		chaintracks:    chaintracksAdapter,
		reorgBroadcast: reorgBroadcast,
		tipBroadcast:   tipBroadcast,
	}

	if arcadeService != nil {
		// Depth of mined txs = tip − blockHeight + 1; resolve the tip through
		// the aggregated CurrentHeight queue (chaintracks first). Wired after
		// construction because the queue lives on walletServices.
		arcadeService.SetChainTipHeight(walletServices.CurrentHeight)
	}

	cacheStore := options.CacheStore
	if cacheStore == nil {
		cacheStore = cachestore.NewMemory(defs.DefaultCacheSize)
	}
	walletServices.validRoots = cacheStore.Store("validroot:" + string(config.Chain))

	if router != nil && len(postEFBatchFuncs) > 0 {
		_, names := walletServices.postEFBatchServices.GetNames()
		walletServices.logger.WarnContext(context.Background(), "PostEFBatch implementations are not used while Arcade is enabled",
			slog.String("services", strings.Join(names, ",")))
	}
	walletServices.logActiveServices()
	return walletServices
}

func (s *WalletServices) logActiveServices() {
	if !s.logger.Enabled(context.Background(), slog.LevelDebug) {
		return
	}

	type loggable interface {
		GetNames() (methodName string, serviceNames []string)
	}

	services := []loggable{
		&s.rawTxServices,
		&s.postEFServices,
		&s.postEFBatchServices,
		&s.postTXServices,
		&s.merklePathServices,
		&s.findChainTipHeaderServices,
		&s.isValidRootForHeightServices,
		&s.currentHeightServices,
		&s.getScriptHashHistoryServices,
		&s.hashToHeaderServices,
		&s.chainHeaderByHeightServices,
		&s.getStatusForTxIDsServices,
		&s.getUtxoStatusServices,
		&s.isUtxoServices,
		&s.bsvExchangeRateServices,
	}

	logAttrs := slices.Map(services, func(e loggable) any {
		methodName, serviceNames := e.GetNames()
		return slog.String(methodName, strings.Join(serviceNames, ","))
	})

	s.logger.DebugContext(context.Background(), "Active services by methods", logAttrs...)
}

// StartBackgroundServices starts all background workers of the wallet services:
// the chaintracks event subscription and, when the broadcast router is enabled,
// the circuit-breaker health probe that recovers the primary broadcaster (Arcade).
// The probe goroutine runs until ctx is canceled. Prefer this over calling
// StartChaintracks directly.
func (s *WalletServices) StartBackgroundServices(ctx context.Context) error {
	if s.broadcastRouter != nil {
		go s.broadcastRouter.breaker.StartHealthProbe(ctx)

		metrics.InitBroadcastCounters(ctx)
		breaker := s.broadcastRouter.breaker
		unregister, err := metrics.RegisterCircuitStateGauge(s.broadcastRouter.primary.name, func() int64 {
			return int64(breaker.State())
		})
		if err != nil {
			return fmt.Errorf("failed to register circuit state gauge: %w", err)
		}
		context.AfterFunc(ctx, unregister)
	}

	return s.StartChaintracks(ctx)
}

// BroadcastStatusEventsAvailable reports whether the primary broadcaster (Arcade) can push
// status events and merkle proofs for this wallet's transactions over SSE. It needs a
// callback token: without one, broadcasts carry no X-CallbackToken and the stream is not
// scoped to this wallet, so no proof would arrive.
func (s *WalletServices) BroadcastStatusEventsAvailable() bool {
	return s.arcade != nil && s.config.Arcade.CallbackToken != ""
}

// BroadcastStatusEvents streams transaction lifecycle status events pushed by the
// primary broadcaster (Arcade SSE stream), invoking onEvent sequentially per event.
// This is the preferred way to learn mined status and merkle proofs when Arcade is
// enabled; MerklePath polling is only a fallback if this stream is unavailable.
// It blocks until ctx is canceled (reconnecting automatically in between) and
// returns an error when Arcade is disabled in the configuration.
func (s *WalletServices) BroadcastStatusEvents(ctx context.Context, lastEventID string, onEvent func(wdk.BroadcastStatusEvent) error) error {
	if s.arcade == nil {
		return fmt.Errorf("broadcast status events are unavailable: arcade is disabled: %w", wdk.ErrNotFoundError)
	}

	err := s.arcade.StreamEvents(ctx, lastEventID, func(ev arcade.StatusEvent) error {
		return onEvent(wdk.BroadcastStatusEvent{
			EventID:      ev.EventID,
			TxID:         ev.TxID,
			Status:       string(ev.TxStatus),
			BlockHash:    ev.BlockHash,
			BlockHeight:  ev.BlockHeight,
			MerklePath:   ev.MerklePath,
			ExtraInfo:    ev.ExtraInfo,
			CompetingTxs: ev.CompetingTxs,
		})
	})
	if err != nil {
		return fmt.Errorf("arcade broadcast status event stream terminated: %w", err)
	}
	return nil
}

// StartChaintracks begins background chaintracks event subscription.
// Must be called after New() to start listening for blockchain events.
func (s *WalletServices) StartChaintracks(ctx context.Context) error {
	if s.chaintracks == nil {
		return nil // chaintracks is disabled
	}

	err := s.chaintracks.Start(ctx, chaintracksclient.Callbacks{
		OnTip: func(bh *chaintracks.BlockHeader) error {
			s.logger.DebugContext(
				ctx, "new chain tip received",
				"height", bh.Height,
				"hash", bh.Hash.String(),
			)
			s.tipBroadcast.broadcast(bh)
			return nil
		},
		OnReorg: func(event *chaintracks.ReorgEvent) error {
			s.logger.InfoContext(
				ctx, "reorg detected",
				"depth", event.Depth,
				"new_tip_hash", event.NewTip.Hash.String(),
				"orphaned_count", len(event.OrphanedHashes),
			)
			// ponytail: purges every cached root; purge only heights above the fork point if reorgs get frequent.
			_ = s.validRoots.Purge(ctx) // a failure is logged by the store; entries then expire via TTL
			s.reorgBroadcast.broadcast(event)
			return nil
		},
	})
	if err != nil {
		return fmt.Errorf("failed to start chaintracks: %w", err)
	}

	s.logger.InfoContext(ctx, "chaintracks started")
	return nil
}

// SubscribeReorgs registers a user-provided channel to receive reorg events.
// Events are never dropped: events the channel cannot take yet are buffered in
// memory and delivered in order. The caller owns the channel and may close it
// once the unsubscribe function has returned.
// Returns an unsubscribe function, or nil if chaintracks is not enabled.
func (s *WalletServices) SubscribeReorgs(ch chan *chaintracks.ReorgEvent) func() {
	if s.reorgBroadcast == nil {
		return nil
	}
	return s.reorgBroadcast.Subscribe(ch)
}

// SubscribeTips registers a user-provided channel to receive new tip events.
// Events are never dropped: events the channel cannot take yet are buffered in
// memory and delivered in order. The caller owns the channel and may close it
// once the unsubscribe function has returned.
// Returns an unsubscribe function, or nil if chaintracks is not enabled.
func (s *WalletServices) SubscribeTips(ch chan *chaintracks.BlockHeader) func() {
	if s.tipBroadcast == nil {
		return nil
	}
	return s.tipBroadcast.Subscribe(ch)
}

// FindChainTipHeader queries multiple chain header services in sequence
// and returns the most recent block header (chain tip) available.
func (s *WalletServices) FindChainTipHeader(ctx context.Context) (_ *wdk.ChainBlockHeader, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-FindChainTipHeader")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	result, err := s.findChainTipHeaderServices.OneByOne(ctx)
	if err != nil {
		if errors.Is(err, servicequeue.ErrEmptyResult) {
			return nil, fmt.Errorf("unable to determine chain tip: all chain header services failed to return a result: %w", err)
		}
		return nil, fmt.Errorf("failed to retrieve latest block header from chain header services: %w", err)
	}
	return result, nil
}

// RawTx attempts to obtain the raw transaction bytes associated with a 32 byte transaction hash (txid).
func (s *WalletServices) RawTx(ctx context.Context, txID string) (_ wdk.RawTxResult, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-RawTx")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	result, err := s.rawTxServices.OneByOne(ctx, txID)
	if err != nil {
		if errors.Is(err, servicequeue.ErrEmptyResult) {
			return wdk.RawTxResult{}, fmt.Errorf("transaction with txID: %s not found: %w", txID, wdk.ErrNotFoundError)
		}
		return wdk.RawTxResult{}, fmt.Errorf("couldn't get rawtx for id %s: %w", txID, err)
	}
	return *result, nil
}

// ChainHeaderByHeight returns serialized block header for given height on active chain.
func (s *WalletServices) ChainHeaderByHeight(ctx context.Context, height uint32) (_ *wdk.ChainBlockHeader, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-ChainHeaderByHeight")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	h, err := s.chainHeaderByHeightServices.OneByOne(ctx, height)
	if err != nil {
		return nil, fmt.Errorf("unable to determine block header: all block header height services failed to return a result: %w", err)
	}
	return h, nil
}

// CurrentHeight returns the height of the active chain
func (s *WalletServices) CurrentHeight(ctx context.Context) (_ uint32, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-CurrentHeight")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	h, err := s.currentHeightServices.OneByOne(ctx)
	if err != nil {
		return 0, fmt.Errorf("all CurrentHeight providers failed: %w", err)
	}
	return h, nil
}

// BsvExchangeRate returns approximate exchange rate US Dollar / BSV, USD / BSV
// This is the US Dollar price of one BSV
func (s *WalletServices) BsvExchangeRate(ctx context.Context) (_ float64, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-BsvExchangeRate")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	bsvExchangeRate, err := s.bsvExchangeRateServices.OneByOne(ctx)
	if err != nil {
		return 0, fmt.Errorf("error during bsvExchangeRate: %w", err)
	}

	return bsvExchangeRate, nil
}

// MerklePath attempts to obtain the merkle proof associated with a 32 byte transaction hash (txid).
func (s *WalletServices) MerklePath(ctx context.Context, txid string) (_ *wdk.MerklePathResult, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-MerklePath")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	result, err := s.merklePathServices.OneByOne(ctx, txid)
	if err != nil {
		if errors.Is(err, servicequeue.ErrEmptyResult) || errors.Is(err, wdk.ErrNotFoundError) {
			return nil, fmt.Errorf("transaction with txID: %s not found: %w", txid, wdk.ErrNotFoundError)
		}
		return nil, fmt.Errorf("couldn't get merkle path for id %s: %w", txid, err)
	}
	return result, nil
}

// ServicesCallHistory returns recent calls and outcome counts per service method and provider.
// With reset, every provider starts a new ResetCounts interval; total counts are kept.
func (s *WalletServices) ServicesCallHistory(reset bool) wdk.ServicesCallHistory {
	return s.callHistory.Snapshot(reset)
}

// PostFromBEEF attempts to broadcast transactions from BEEF to all configured services.
func (s *WalletServices) PostFromBEEF(ctx context.Context, beef *transaction.Beef, txIDs []string) (_ wdk.PostFromBeefResult, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-PostFromBEEF")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	txutils.BindBumpsAndTransactions(beef, s.logger)

	// check if beef contains only one child transaction
	if err := txutils.ValidateSingleLeafTx(beef); err != nil {
		// Return error as service error for each txID, not as Go error
		return []*wdk.PostFromBEEFServiceResult{{
			Name:  "PostFromBEEF Validation",
			Error: err,
		}}, nil
	}

	// Hydrate only the subject txs' direct inputs — EF conversion needs each
	// input's source output, nothing deeper. The broadcast path may carry a
	// direct-sources-only BEEF (own-wallet spends; see WithDirectSourcesOnly)
	// where grandparents are intentionally absent.
	if err := txutils.HydrateBEEFSubjects(beef, txIDs); err != nil {
		return nil, fmt.Errorf("failed to hydrate beef for script verification: %w", err)
	}

	pending, pendingErr := pendingBroadcasts(beef, txIDs)
	if pendingErr != nil {
		return nil, pendingErr
	}
	allResults := make([]*wdk.PostFromBEEFServiceResult, 0)
	if len(pending) == 0 {
		return allResults, nil
	}

	// Arcade-first routing with circuit-breaker failover.
	if s.broadcastRouter != nil {
		for _, p := range pending {
			results := s.broadcastRouter.broadcast(ctx, p.tx, p.txID)
			allResults = append(allResults, results...)
			if len(results) > 0 && errors.Is(results[len(results)-1].Error, wdk.ErrBroadcastRateLimited) {
				// pending is ordered parents first: the rest may spend this tx, so it must
				// not go out ahead of it. Without a result of their own they stay retryable too.
				break
			}
		}
		return allResults, nil
	}

	// legacy path (Arcade disabled, e.g. testnet): broadcast via the parallel queues
	return s.postToAll(ctx, pending)
}

// pendingBroadcast is a transaction PostFromBEEF has to post.
type pendingBroadcast struct {
	txID string
	tx   *broadcastTx
}

// pendingBroadcasts returns the transactions of txIDs to post, in order, skipping mined ones.
// After HydrateBEEFSubjects every subject is in beef and every input with a SourceTXID has its
// source, so neither error is expected: EF could then fail only for an input without a
// SourceTXID, which no transaction from a BEEF has.
func pendingBroadcasts(beef *transaction.Beef, txIDs []string) ([]pendingBroadcast, error) {
	pending := make([]pendingBroadcast, 0, len(txIDs))
	for _, txID := range txIDs {
		tx := beef.FindTransaction(txID)
		if tx == nil {
			return nil, fmt.Errorf("transaction %s not found in beef", txID)
		}
		if tx.MerklePath != nil {
			continue
		}
		ef, err := tx.EF()
		if err != nil {
			return nil, fmt.Errorf("failed to get ef from tx %s: %w", txID, err)
		}
		pending = append(pending, pendingBroadcast{txID: txID, tx: newBroadcastTx(ef, tx.Bytes())})
	}
	return pending, nil
}

// postToAll posts the transactions, in order, to every PostEF and PostTX service: the
// broadcast-to-all path used when Arcade is disabled. Each transaction goes to the per-tx
// services in parallel, one transaction after the other; the PostEFBatch services get all of
// them in one call, which runs alongside. The results are grouped per transaction, in the
// order of the transactions: its PostEF results in registration order, then its PostTX results.
func (s *WalletServices) postToAll(ctx context.Context, pending []pendingBroadcast) ([]*wdk.PostFromBEEFServiceResult, error) {
	hasPostEF, hasPostTX := s.hasPostEFServices(), s.hasPostTXServices()
	if len(s.postEFOrder) == 0 && !hasPostTX {
		return nil, fmt.Errorf("no services registered for broadcasting")
	}

	batchResults := make([][]*servicequeue.NamedResult[*wdk.PostedTxID], len(pending))
	var wg sync.WaitGroup
	if s.postEFBatchServices.Len() > 0 {
		wg.Go(func() { batchResults = s.postEFBatch(ctx, pending) })
	}

	perTxEF := make([][]*servicequeue.NamedResult[*wdk.PostedTxID], len(pending))
	perTxTX := make([][]*servicequeue.NamedResult[*wdk.PostedTxID], len(pending))
	for i, p := range pending {
		if hasPostEF {
			perTxEF[i], _ = s.postEFServices.All(ctx, p.tx.efHex(), p.txID)
		}
		if hasPostTX {
			perTxTX[i], _ = s.postTXServices.All(ctx, p.tx.rawTx)
		}
	}
	wg.Wait()

	allResults := make([]*wdk.PostFromBEEFServiceResult, 0, len(pending)*(len(s.postEFOrder)+1))
	for i := range pending {
		allResults = append(allResults, slices.Map(s.mergePostEFResults(perTxEF[i], batchResults[i]), s.mapToPostBEEFServiceResult)...)
		allResults = append(allResults, slices.Map(perTxTX[i], s.mapToPostBEEFServiceResult)...)
	}
	return allResults, nil
}

// postEFBatch posts every transaction to each PostEFBatch service in one call and returns the
// results per transaction. The services must answer in the order of the transactions; a result
// for another txid is kept, as Aggregated keys by txid, but logged as a warning.
func (s *WalletServices) postEFBatch(ctx context.Context, pending []pendingBroadcast) [][]*servicequeue.NamedResult[*wdk.PostedTxID] {
	items := make([]EFTransaction, len(pending))
	for i, p := range pending {
		items[i] = EFTransaction{TxID: p.txID, EF: p.tx.ef}
	}
	// Never ErrNoServicesRegistered: the caller checks the queue is not empty.
	perItem, _ := s.postEFBatchServices.All(ctx, items)
	for i, results := range perItem {
		for _, r := range results {
			if r.IsNotError() && r.MustGetValue().TxID != items[i].TxID {
				s.logger.WarnContext(ctx, "PostEFBatch result is for another transaction than the one at its position",
					slog.String("service", r.Name()), slog.String("txID", items[i].TxID), slog.String("resultTxID", r.MustGetValue().TxID))
			}
		}
	}
	return perItem
}

// mergePostEFResults returns the PostEF and PostEFBatch results of one transaction in rank order.
func (s *WalletServices) mergePostEFResults(perTx, batch []*servicequeue.NamedResult[*wdk.PostedTxID]) []*servicequeue.NamedResult[*wdk.PostedTxID] {
	if len(batch) == 0 {
		return perTx
	}
	if len(perTx) == 0 {
		return batch
	}
	merged := goslices.Concat(perTx, batch)
	goslices.SortStableFunc(merged, func(a, b *servicequeue.NamedResult[*wdk.PostedTxID]) int {
		return s.postEFOrder[a.Name()] - s.postEFOrder[b.Name()]
	})
	return merged
}

func (s *WalletServices) hasPostEFServices() bool {
	return s.postEFServices.Len() > 0
}

func (s *WalletServices) hasPostTXServices() bool {
	return s.postTXServices.Len() > 0
}

// UtxoStatus attempts to determine the UTXO status of a transaction output.
//
// Cycles through configured transaction processing services attempting to get a valid response.
func (s *WalletServices) UtxoStatus(
	output string,
	outputFormat UtxoStatusOutputFormat,
	useNext bool,
) (UtxoStatusResult, error) {
	panic("Not implemented yet")
}

// IsValidRootForHeight verifies the Merkle-root for a block height.
func (s *WalletServices) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (_ bool, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-IsValidRootForHeight")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	// A cache error is just a miss: the store logs it and the providers are asked as usual.
	if _, hit, _ := s.validRoots.Get(ctx, validRootKey(root, height)); hit {
		return true, nil
	}

	ok, err := s.isValidRootForHeightServices.OneByOne(ctx, root, height)
	if err != nil {
		if errors.Is(err, servicequeue.ErrEmptyResult) {
			return false, fmt.Errorf("all IsValidRootForHeight providers failed for height %d", height)
		}
		return false, fmt.Errorf("failed to validate Merkle root %s for height %d: %w", root, height, err)
	}

	// Only a positive answer is cached: false can mean the provider has not caught up with the tip yet.
	if ok {
		_ = s.validRoots.Set(ctx, validRootKey(root, height), nil, validRootTTL)
	}
	return ok, nil
}

// GetScriptHashHistory retrieves both confirmed and unconfirmed transaction history for a script hash
func (s *WalletServices) GetScriptHashHistory(ctx context.Context, scriptHash string) (_ *wdk.ScriptHistoryResult, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-GetScriptHashHistory")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	result, err := s.getScriptHashHistoryServices.OneByOne(ctx, scriptHash)
	if err != nil {
		if errors.Is(err, servicequeue.ErrEmptyResult) {
			return nil, fmt.Errorf("script hash %s not found in history: %w", scriptHash, wdk.ErrNotFoundError)
		}
		return nil, fmt.Errorf("failed to get script history: %w", err)
	}
	return result, nil
}

// HashToHeader attempts to retrieve BlockHeader by its hash
func (s *WalletServices) HashToHeader(ctx context.Context, hash string) (_ *wdk.ChainBlockHeader, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-HashToHeader")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	result, err := s.hashToHeaderServices.OneByOne(ctx, hash)
	if err != nil {
		if errors.Is(err, servicequeue.ErrEmptyResult) {
			return nil, fmt.Errorf("block hash %s not found in any header service: %w", hash, wdk.ErrNotFoundError)
		}
		return nil, fmt.Errorf("couldn't get block header for hash %s: %w", hash, err)
	}
	return result, nil
}

// GetUtxoStatus retrieves the UTXO status for a given script hash and outpoint.
func (s *WalletServices) GetUtxoStatus(ctx context.Context, scriptHash string, outpoint *transaction.Outpoint) (_ *wdk.UtxoStatusResult, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-GetUtxoStatus")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	result, err := s.getUtxoStatusServices.OneByOne(ctx, scriptHash, outpoint)
	if err != nil {
		if errors.Is(err, servicequeue.ErrEmptyResult) {
			return nil, fmt.Errorf("no UTXO status found for script hash %s", scriptHash)
		}
		return nil, fmt.Errorf("failed to get UTXO status: %w", err)
	}
	return result, nil
}

// IsUtxo checks if the given outpoint is a UTXO for the specified script hash.
func (s *WalletServices) IsUtxo(ctx context.Context, scriptHash string, outpoint *transaction.Outpoint) (_ bool, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-IsUtxo")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if scriptHash == "" {
		return false, fmt.Errorf("scriptHash is required")
	}
	if outpoint == nil {
		return false, fmt.Errorf("outpoint is required")
	}

	result, err := s.isUtxoServices.OneByOne(ctx, scriptHash, outpoint)
	if err != nil {
		if errors.Is(err, servicequeue.ErrEmptyResult) {
			return false, fmt.Errorf("no UTXO status found for script hash %s and outpoint %s", scriptHash, outpoint)
		}
		return false, fmt.Errorf("failed to check UTXO status: %w", err)
	}

	return result, nil
}

// GetStatusForTxIDs returns depth/status info for a list of txIDs.
func (s *WalletServices) GetStatusForTxIDs(ctx context.Context, txIDs []string) (_ *wdk.GetStatusForTxIDsResult, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-GetStatusForTxIDs")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if len(txIDs) == 0 {
		return nil, fmt.Errorf("no txIDs provided")
	}

	res, err := s.getStatusForTxIDsServices.OneByOne(ctx, txIDs)
	if err != nil {
		if errors.Is(err, servicequeue.ErrEmptyResult) {
			return nil, fmt.Errorf("no status found for provided txIDs: %w", wdk.ErrNotFoundError)
		}
		return nil, fmt.Errorf("failed to get status for txIDs: %w", err)
	}
	return res, nil
}

// GetBEEF retrieves the BEEF structure for a given transaction ID.
// It recursively fetches transaction ancestry up to a configured depth limit and merges transaction data, merkle paths, and input ancestry into the BEEF structure.
// Use optional knownTxIDs to skip fetching of already-known transactions in the ancestry tree.
func (s *WalletServices) GetBEEF(ctx context.Context, txID string, knownTxIDs []string) (_ *transaction.Beef, err error) {
	ctx, span := tracing.StartTracing(ctx, "Services-GetBEEF")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	beef := transaction.NewBeefV2()

	knownTxIDsLookup := make(map[string]struct{}, len(knownTxIDs))
	for _, knownTxID := range knownTxIDs {
		knownTxIDsLookup[knownTxID] = struct{}{}
	}

	var txGetter func(txID string, depth uint) error
	txGetter = func(txID string, depth uint) error {
		if depth > s.config.GetBeefMaxDepth {
			return fmt.Errorf("max depth of recursion reached: %d", s.config.GetBeefMaxDepth)
		}

		var rawTxResult wdk.RawTxResult
		rawTxResult, err = s.RawTx(ctx, txID)
		if err != nil {
			return fmt.Errorf("failed to get raw transaction for txID %q: %w", txID, err)
		}

		if rawTxResult.RawTx == nil {
			return fmt.Errorf("raw transaction for txID %s is nil", txID)
		}

		var tx *transaction.Transaction
		tx, err = transaction.NewTransactionFromBytes(rawTxResult.RawTx)
		if err != nil {
			return fmt.Errorf("failed to create transaction from raw bytes for txID %q: %w", txID, err)
		}

		var merklePathResult *wdk.MerklePathResult
		merklePathResult, err = s.MerklePath(ctx, txID)
		if err != nil && !errors.Is(err, wdk.ErrNotFoundError) {
			return fmt.Errorf("failed to get merkle path for txID %q: %w", txID, err)
		}

		isMined := merklePathResult != nil && merklePathResult.MerklePath != nil

		if isMined {
			tx.MerklePath = merklePathResult.MerklePath
		}

		_, err = beef.MergeTransaction(tx)
		if err != nil {
			return fmt.Errorf("failed to merge transaction txID %q: %w", txID, err)
		}

		if isMined {
			return nil
		}

		for _, input := range tx.Inputs {
			beefTx := beef.Transactions[*input.SourceTXID]
			if beefTx == nil {
				sourceTxID := input.SourceTXID.String()
				if _, exists := knownTxIDsLookup[sourceTxID]; exists {
					beef.MergeTxidOnly(input.SourceTXID)
					continue
				}

				err = txGetter(sourceTxID, depth+1)
				if err != nil {
					return fmt.Errorf("failed to get beef for txID %q at depth %d: %w", sourceTxID, depth, err)
				}
			}
		}

		return nil
	}

	err = txGetter(txID, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to get BEEF for subject TxID %q: %w", txID, err)
	}

	return beef, nil
}

// NLockTimeIsFinal checks if the provided value is a valid nLockTime and whether it is final.
func (s *WalletServices) NLockTimeIsFinal(ctx context.Context, txOrLockTime any) (bool, error) {
	heightProvider := s
	isFinal, err := wdk.NLockTimeIsFinal(ctx, heightProvider, txOrLockTime)
	if err != nil {
		return false, fmt.Errorf("failed to parse nLockTime or final: %w", err)
	}
	return isFinal, nil
}

// HashOutputScript returns the little-endian SHA256 hash of a hex-encoded script as a hex string.
func (s *WalletServices) HashOutputScript(scriptHex string) (string, error) {
	outputScript, err := txutils.HashOutputScript(scriptHex)
	if err != nil {
		return "", fmt.Errorf("failed to hash output script: %w", err)
	}
	return outputScript, nil
}

// FiatExchangeRate returns approximate exchange rate currency per base.
// Uses config.FiatExchangeRates as the source.
func (s *WalletServices) FiatExchangeRate(currency defs.Currency, base *defs.Currency) float64 {
	rates := s.config.FiatExchangeRates.Rates

	baseCurrency := defs.USD
	if base != nil {
		baseCurrency = *base
	}

	currencyRate, ok1 := rates[currency]
	baseRate, ok2 := rates[baseCurrency]

	if !ok1 || !ok2 || baseRate == 0 {
		return 0
	}

	return currencyRate / baseRate
}

func (s *WalletServices) mapToPostBEEFServiceResult(r *servicequeue.NamedResult[*wdk.PostedTxID]) *wdk.PostFromBEEFServiceResult {
	if r.IsError() {
		return &wdk.PostFromBEEFServiceResult{
			Name:  r.Name(),
			Error: r.MustGetError(),
		}
	}
	return &wdk.PostFromBEEFServiceResult{
		Name:             r.Name(),
		PostedBEEFResult: &wdk.PostedBEEF{TxIDResults: []wdk.PostedTxID{*r.MustGetValue()}},
	}
}

// postEFMethods returns the per-transaction PostEF methods and the PostEFBatch methods of the
// implementations, and the rank of every one of them by name: registration order, or the
// modifier's order.
//
// Without a modifier, an implementation with PostEFBatch is called only through it. With a
// modifier, every implementation takes part in the PostEF list the modifier gets - one with
// only PostEFBatch as a PostEF of one transaction - and there are no batch methods, so the
// modifier keeps control over every broadcaster as it always has.
func postEFMethods(
	implementations []Named[Implementation],
	modifier func([]Named[PostEFFunc]) []Named[PostEFFunc],
) (perTx []Named[PostEFFunc], batch []Named[PostEFBatchFunc], order map[string]int) {
	order = make(map[string]int)
	rank := func(name string) {
		if _, ok := order[name]; !ok {
			order[name] = len(order)
		}
	}

	if modifier != nil {
		perTx = modifier(collectSingleMethodImplementations(implementations, func(it Implementation) PostEFFunc {
			if it.PostEF == nil && it.PostEFBatch != nil {
				return postEFViaBatch(it.PostEFBatch)
			}
			return it.PostEF
		}))
		for _, it := range perTx {
			rank(it.Name)
		}
		return perTx, nil, order
	}

	for _, it := range implementations {
		switch {
		case it.Item.PostEFBatch != nil:
			batch = append(batch, Named[PostEFBatchFunc]{Name: it.Name, Item: it.Item.PostEFBatch})
		case it.Item.PostEF != nil:
			perTx = append(perTx, Named[PostEFFunc]{Name: it.Name, Item: it.Item.PostEF})
		default:
			continue
		}
		rank(it.Name)
	}
	return perTx, batch, order
}

// postEFViaBatch adapts a PostEFBatch method to a PostEF of one transaction.
func postEFViaBatch(batch PostEFBatchFunc) PostEFFunc {
	return func(ctx context.Context, efHex, txID string) (*wdk.PostedTxID, error) {
		ef, err := hex.DecodeString(efHex)
		if err != nil {
			return nil, fmt.Errorf("failed to decode ef hex of tx %s: %w", txID, err)
		}
		results, err := batch(ctx, []EFTransaction{{TxID: txID, EF: ef}})
		if err != nil {
			return nil, err
		}
		if len(results) != 1 {
			return nil, fmt.Errorf("batch service returned %d results for 1 transaction", len(results))
		}
		return results[0], nil
	}
}

// unlessBroadcastDisabled returns svc as a broadcast failover target, or nil when its
// configuration keeps it out of broadcasting.
func unlessBroadcastDisabled[T any](svc *T, disabled bool) *T {
	if disabled {
		return nil
	}
	return svc
}
