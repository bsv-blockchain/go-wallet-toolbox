package testabilities

import (
	"context"
	"log/slog"
	"net/http"
	"testing"

	"github.com/go-resty/resty/v2"
	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/fixtures/testusers"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/testservices"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/testutils"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type ServicesFixture interface {
	Bitails() testservices.BitailsFixture
	WhatsOnChain() testservices.WhatsOnChainFixture
	ARC() testservices.ARCFixture
	BHS() testservices.BHSFixture
	ServicesSniffer() *testutils.HTTPSniffer
	Transport() *httpmock.MockTransport
}

type ProviderFixture interface {
	ServicesFixture

	WithNetwork(network defs.BSVNetwork) ProviderFixture
	WithCommission(commission defs.Commission) ProviderFixture
	WithFeeModel(feeModel defs.FeeModel) ProviderFixture
	WithRandomizer(randomizer wdk.Randomizer) ProviderFixture
	WithFailAbandonedMinTxAge(seconds uint) ProviderFixture
	WithSynchronizeTxStatuses(config defs.SynchronizeTxStatuses) ProviderFixture
	WithReorg(config defs.Reorg) ProviderFixture
	WithChangeBasket(cfg defs.ChangeBasket) ProviderFixture
	WithUTXOManagement(cfg defs.UTXOManagement) ProviderFixture
	// WithSSEProofs makes the storage see services that push proofs over Arcade SSE.
	WithSSEProofs() ProviderFixture
	WithGroupCommit(cfg defs.GroupCommit) ProviderFixture
	WithLogger(logger *slog.Logger) ProviderFixture
	WithBackgroundBroadcasterChannel(ch chan<- wdk.CurrentTxStatus) ProviderFixture

	GORM() *storage.Provider
	GORMWithCleanDatabase() *storage.Provider

	StorageIdentityKey() string

	BeefVerifier() BeefVerifierFixture
	ScriptsVerifier() ScriptsVerifierFixture
}

// merkleRootConfirmed is the BHS verdict for a merkle root on the main chain.
const merkleRootConfirmed = "CONFIRMED"

type providerFixture struct {
	testservices.ServicesFixture

	network                defs.BSVNetwork
	commission             defs.Commission
	feeModel               defs.FeeModel
	failAbandoned          defs.FailAbandoned
	syncTxStatuses         defs.SynchronizeTxStatuses
	reorg                  defs.Reorg
	changeBasket           defs.ChangeBasket
	utxoManagement         defs.UTXOManagement
	sseProofs              bool
	groupCommit            defs.GroupCommit
	broadcasterChannel     chan<- wdk.CurrentTxStatus
	randomizer             wdk.Randomizer
	services               wdk.Services
	beefVerifierFixture    *beefVerifierFixture
	scriptsVerifierFixture *scriptsVerifierFixture
	storagePrivKey         string
	storageName            string
	providers              []*storage.Provider
	providerOptions        []storage.ProviderOption

	t               testing.TB
	require         *require.Assertions
	logger          *slog.Logger
	db              *database.Database
	servicesSniffer *testutils.HTTPSniffer
}

func (p *providerFixture) WithNetwork(network defs.BSVNetwork) ProviderFixture {
	p.network = network
	return p
}

func (p *providerFixture) WithCommission(commission defs.Commission) ProviderFixture {
	p.commission = commission
	return p
}

func (p *providerFixture) WithFeeModel(feeModel defs.FeeModel) ProviderFixture {
	p.feeModel = feeModel
	return p
}

func (p *providerFixture) WithRandomizer(randomizer wdk.Randomizer) ProviderFixture {
	p.randomizer = randomizer
	return p
}

func (p *providerFixture) WithFailAbandonedMinTxAge(seconds uint) ProviderFixture {
	p.failAbandoned = defs.FailAbandoned{
		MinTransactionAgeSeconds: seconds,
	}
	return p
}

func (p *providerFixture) WithSynchronizeTxStatuses(config defs.SynchronizeTxStatuses) ProviderFixture {
	p.syncTxStatuses = config
	return p
}

func (p *providerFixture) WithReorg(config defs.Reorg) ProviderFixture {
	p.reorg = config
	return p
}

func (p *providerFixture) WithChangeBasket(cfg defs.ChangeBasket) ProviderFixture {
	p.changeBasket = cfg
	return p
}

func (p *providerFixture) WithUTXOManagement(cfg defs.UTXOManagement) ProviderFixture {
	p.utxoManagement = cfg
	return p
}

func (p *providerFixture) WithGroupCommit(cfg defs.GroupCommit) ProviderFixture {
	p.groupCommit = cfg
	return p
}

func (p *providerFixture) WithSSEProofs() ProviderFixture {
	p.sseProofs = true
	return p
}

// sseProofServices reports Arcade SSE as available without opening a stream.
type sseProofServices struct {
	wdk.Services
}

func (sseProofServices) BroadcastStatusEventsAvailable() bool { return true }

func (p *providerFixture) storageServices() wdk.Services {
	if p.sseProofs {
		return sseProofServices{Services: p.services}
	}
	return p.services
}

// WithLogger replaces the provider's, the services' and the database's SQL trace test logger,
// e.g. with a quiet one in benchmarks. Call it before GORM(): sessions copy the gorm logger.
func (p *providerFixture) WithLogger(logger *slog.Logger) ProviderFixture {
	p.logger = logger
	p.db.DB.Logger = database.NewSlogGormLogger(logging.Child(logger, "database"))
	return p
}

func (p *providerFixture) WithBackgroundBroadcasterChannel(ch chan<- wdk.CurrentTxStatus) ProviderFixture {
	p.broadcasterChannel = ch
	return p
}

func (p *providerFixture) withServices() ProviderFixture {
	p.ARC().IsUpAndRunning()
	// Proofs are checked against the main chain before they are stored: every merkle root is on
	// it unless a test says otherwise (BHS().OnMerkleRootVerifyResponse replaces this responder).
	p.BHS().OnMerkleRootVerifyResponse(0, "", merkleRootConfirmed)

	mockTransport := p.Transport()
	p.servicesSniffer = testutils.NewHTTPSniffer(mockTransport)
	client := resty.New()
	client.SetTransport(p.servicesSniffer)

	config := defs.DefaultServicesConfig(p.network)
	config.BHS.Enabled = true
	// NOTE: tests should not be slowed down by the client-side WoC rate limiter
	config.WhatsOnChain.RequestsPerSecond = 10000

	p.services = services.New(
		p.logger,
		config,
		services.WithRestyClient(client),
		services.WithWhatsOnChainHTTPClient(&http.Client{Transport: p.servicesSniffer}),
	)
	return p
}

func (p *providerFixture) ServicesSniffer() *testutils.HTTPSniffer {
	p.t.Helper()
	require.NotNil(p.t, p.servicesSniffer, "Sniffer() called without setting up services fixture")
	return p.servicesSniffer
}

func (p *providerFixture) GORM() *storage.Provider {
	p.t.Helper()
	provider := p.GORMWithCleanDatabase()

	p.seedUsers(provider)

	return provider
}

func (p *providerFixture) GORMWithCleanDatabase() *storage.Provider {
	p.t.Helper()
	p.withServices()

	storageIdentityKey, err := wdk.IdentityKey(p.storagePrivKey)
	p.require.NoError(err)

	options := []storage.ProviderOption{
		storage.WithBackgroundBroadcasterContext(p.t.Context()),
		storage.WithLogger(p.logger),
		storage.WithGORM(p.db.DB),
		storage.WithRandomizer(p.randomizer),
		storage.WithBeefVerifier(p.beefVerifierFixture.Verifier(p.services)),
		storage.WithScriptsVerifier(p.scriptsVerifierFixture.Verifier()),
		storage.WithFeeModel(p.feeModel),
		storage.WithCommission(p.commission),
		storage.WithFailAbandoned(p.failAbandoned),
		storage.WithSynchronizeTxStatuses(p.syncTxStatuses),
		storage.WithReorg(p.reorg),
		storage.WithChangeBasket(p.changeBasket),
		storage.WithUTXOManagement(p.utxoManagement),
		storage.WithGroupCommit(p.groupCommit),
		storage.WithBackgroundBroadcasterChannel(p.broadcasterChannel),
	}
	activeStorage, err := storage.NewGORMProvider(p.network, p.storageServices(), append(options, p.providerOptions...)...)
	p.require.NoError(err)

	_, err = activeStorage.Migrate(p.t.Context(), p.storageName, storageIdentityKey)
	p.require.NoError(err)

	p.providers = append(p.providers, activeStorage)

	return activeStorage
}

func (p *providerFixture) StorageIdentityKey() string {
	p.t.Helper()
	identityKey, err := wdk.IdentityKey(p.storagePrivKey)
	require.NoError(p.t, err)

	return identityKey
}

func (p *providerFixture) seedUsers(provider *storage.Provider) {
	for _, user := range testusers.All() {
		res, err := provider.FindOrInsertUser(p.t.Context(), user.IdentityKey(p.t))
		p.require.NoError(err)

		user.ID = res.User.UserID
	}
}

func (p *providerFixture) Cleanup() {
	p.t.Helper()
	for _, provider := range p.providers {
		provider.Stop(context.Background())
	}
}

func (p *providerFixture) BeefVerifier() BeefVerifierFixture {
	p.t.Helper()
	return p.beefVerifierFixture
}

func (p *providerFixture) ScriptsVerifier() ScriptsVerifierFixture {
	p.t.Helper()
	return p.scriptsVerifierFixture
}
