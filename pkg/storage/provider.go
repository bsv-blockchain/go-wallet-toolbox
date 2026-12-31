package storage

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/go-softwarelab/common/pkg/must"
	"github.com/go-softwarelab/common/pkg/slices"
	"github.com/go-softwarelab/common/pkg/to"
	"go.opentelemetry.io/otel/attribute"
	"gorm.io/gorm"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/metrics"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/specops"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/actionstore"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/genquery"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/dbretry"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/funder"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/groupcommit"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/repo"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/validate"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/crud"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/actions"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/sync"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/tracing"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

// ErrAuthorization is an error that indicates that the user is not authorized to perform the action.
var ErrAuthorization = fmt.Errorf("access is denied due to an authorization error")

// Provider is a storage provider.
type Provider struct {
	Chain    defs.BSVNetwork
	Database *database.Database

	repo          *repo.Repositories
	actions       *actions.Actions
	tunableFunder *funder.SQL
	options       *ProviderConfig
	logger        *slog.Logger
	services      wdk.Services

	defaultChangeBasket atomic.Pointer[wdk.BasketConfiguration]

	// fuelDenomination is the resolved fuel UTXO value in satoshis when the
	// throughput strategy is enabled; 0 under the privacy strategy.
	fuelDenomination uint64

	// unregisterPoolGauges removes the OTel pool gauge callback on Stop;
	// nil under the privacy strategy.
	unregisterPoolGauges func()

	// unregisterBroadcasterGauges removes the OTel delayed-broadcast queue gauge
	// callback on Stop. Unlike the pool gauges this is registered for every
	// strategy, because the delayed-broadcast queue is always in play.
	unregisterBroadcasterGauges func()

	// groupCommit is the group committer when DBConfig.GroupCommit is enabled, else nil.
	groupCommit *groupcommit.Committer[actions.GroupScope]
}

type providersWrapper struct {
	r *repo.Repositories
}

func (p *providersWrapper) TransactionsRepo() actions.TransactionsRepo { return p.r.Transactions }
func (p *providersWrapper) OutputRepo() actions.OutputRepo             { return p.r.Outputs }
func (p *providersWrapper) KnownTxRepo() actions.KnownTxRepo           { return p.r.KnownTx }
func (p *providersWrapper) UTXORepo() actions.UTXORepo                 { return p.r.UTXOs }
func (p *providersWrapper) BasketRepo() actions.BasketRepo             { return p.r.OutputBaskets }
func (p *providersWrapper) CommissionRepo() actions.CommissionRepo     { return p.r.Commission }
func (p *providersWrapper) KeyValueRepo() actions.KeyValueRepo         { return p.r.KeyValue }

type uow struct {
	db *gorm.DB
	// query is built over db once; each transaction binds a copy of it to its connection
	// instead of building every table of the generated query again.
	query  *genquery.Query
	logger *slog.Logger
	random wdk.Randomizer
}

// Do runs fn inside a single database transaction, re-running the whole transaction when the
// engine rolls it back to break a conflict with a concurrent session. The repositories fn
// receives are bound to that transaction and therefore do not retry on their own; this is the
// only layer that can, because only it can release every lock and start over.
//
// fn is re-run from the top, so its CAS guards re-evaluate against current state. Every closure
// passed here writes only to the database, which is what makes re-running it safe.
func (u *uow) Do(ctx context.Context, fn func(ctx context.Context, p actions.Providers) error) error {
	return dbretry.Do(ctx, u.logger, u.random, func() error {
		return u.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			txRepos := repo.NewSQLRepositoriesWithQuery(tx, u.query.BindTx(tx), dbretry.NoRetry())
			return fn(ctx, &providersWrapper{txRepos})
		})
	})
}

var _ wdk.WalletStorageProvider = (*Provider)(nil)

// warnIfZeroFeeOnMainnet logs a warning when a 0 sat/kb fee model is used on
// mainnet. FeeModel.Validate accepts 0 for fee-free private/test networks, but
// mainnet miners reject transactions that pay no fee.
func warnIfZeroFeeOnMainnet(log *slog.Logger, chain defs.BSVNetwork, feeModel defs.FeeModel) {
	if chain == defs.NetworkMainnet && feeModel.Value == 0 {
		logging.DefaultIfNil(log).Warn("fee model is 0 sat/kb on mainnet; miners will reject these transactions",
			slog.String("network", string(chain)))
	}
}

// NewGORMProvider creates a new storage provider with GORM repository.
func NewGORMProvider(chain defs.BSVNetwork, services wdk.Services, opts ...ProviderOption) (*Provider, error) {
	if services == nil {
		return nil, fmt.Errorf("no services provided")
	}

	options := to.OptionsWithDefault(defaultProviderOptions(services), opts...)
	if err := options.verify(); err != nil {
		return nil, fmt.Errorf("invalid provider options: %w", err)
	}

	log := options.Logger

	warnIfZeroFeeOnMainnet(log, chain, options.FeeModel)

	db, err := configureDatabase(log, options.DBConfig, &options)
	if err != nil {
		return nil, err
	}

	repos := db.CreateRepositories()

	log = logging.Child(log, "GormStorageProvider")

	tunableFunder := options.Funder
	if tunableFunder == nil {
		tunableFunder = db.CreateFunder(options.FeeModel, options.ChangeBasket.MaxChangeOutputsPerTx)
	}

	defaultBasketCfg := wdk.BasketConfiguration{
		Name:                    wdk.BasketNameForChange,
		NumberOfDesiredUTXOs:    options.ChangeBasket.NumberOfDesiredUTXOs,
		MinimumDesiredUTXOValue: options.ChangeBasket.MinimumDesiredUTXOValue,
	}

	var fuelDenomination uint64
	if options.UTXOManagement.Enabled() {
		// verify() already validated the throughput config, so derivation cannot fail here.
		fuelDenomination, err = options.UTXOManagement.Throughput.Denomination(options.FeeModel, options.Commission)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve fuel denomination: %w", err)
		}
	}

	// A nil interface (not a nil *Committer) keeps every call site on its ungrouped path.
	var group actions.GroupCommitter
	var committer *groupcommit.Committer[actions.GroupScope]
	if gc := options.DBConfig.GroupCommit; gc.Enabled {
		warnGroupCommitDialect(log, db.DB.Name())
		committer = groupcommit.New(db.DB, log, gc, actions.NewGroupScope)
		group = committer
	}

	p := &Provider{
		Chain:         chain,
		Database:      db,
		repo:          repos,
		tunableFunder: tunableFunder,
		actions: actions.New(
			options.BackgroundBroadcasterContext,
			log,
			actionstore.SQL{Funder: tunableFunder, Repos: repos},
			options.Commission,
			repos,
			&uow{db: db.DB, query: genquery.Use(db.DB), logger: log, random: options.Randomizer},
			options.Randomizer,
			services,
			options.SynchronizeTxStatusesConfig,
			options.Reorg.ReproveDelay(),
			options.beefVerifier(),
			options.scriptsVerifier(),
			options.BackgroundBroadcasterChannel,
			actions.ThroughputConfig{
				Enabled:            options.UTXOManagement.Enabled(),
				Denomination:       fuelDenomination,
				SpendPolicy:        options.UTXOManagement.Throughput.SpendPolicy,
				PoolBasket:         options.UTXOManagement.Throughput.PoolBasket,
				ReserveBasket:      options.UTXOManagement.Throughput.ReserveBasket,
				FanoutOutputsPerTx: options.UTXOManagement.Throughput.FanoutOutputsPerTx,
				TargetTPS:          options.UTXOManagement.Throughput.TargetTPS,
			},
			options.BackgroundBroadcaster,
			group,
		),
		options:          &options,
		logger:           log,
		services:         services,
		fuelDenomination: fuelDenomination,
		groupCommit:      committer,
	}
	p.defaultChangeBasket.Store(&defaultBasketCfg)

	p.unregisterBroadcasterGauges, err = metrics.RegisterBroadcasterQueueGauges(p.actions.BroadcasterQueueStats)
	if err != nil {
		p.closeGroupCommit()
		return nil, fmt.Errorf("failed to register broadcaster queue gauges: %w", err)
	}

	if options.UTXOManagement.Enabled() {
		p.unregisterPoolGauges, err = metrics.RegisterPoolGauges(metrics.PoolGaugeConfig{
			PoolBasket:        options.UTXOManagement.Throughput.PoolBasket,
			ReserveBasket:     options.UTXOManagement.Throughput.ReserveBasket,
			Denomination:      fuelDenomination,
			TargetTPS:         options.UTXOManagement.Throughput.TargetTPS,
			FanoutFeeOverhead: 0.15,
		}, p.poolSnapshot)
		if err != nil {
			p.closeGroupCommit()
			return nil, fmt.Errorf("failed to register pool gauges: %w", err)
		}
	}

	return p, nil
}

// closeGroupCommit stops the committer's workers when NewGORMProvider fails after starting them.
func (p *Provider) closeGroupCommit() {
	if p.groupCommit == nil {
		return
	}
	if err := p.groupCommit.Close(context.Background()); err != nil {
		p.logger.Warn("Group commit did not drain cleanly", slog.Any("err", err))
	}
}

// warnGroupCommitDialect warns when group commit is enabled on Postgres, where it was measured
// slower than ungrouped transactions: it is intended for SQLite's single writer.
func warnGroupCommitDialect(logger *slog.Logger, dialect string) {
	if dialect != "postgres" {
		return
	}
	logger.Warn("group commit is enabled on Postgres, where it was measured slower than without it; it is intended for SQLite",
		slog.String("dialect", dialect))
}

// poolSnapshot returns the not-reserved UTXO inventory grouped by basket and
// status. It runs once per metrics export interval, never on the funding path.
func (p *Provider) poolSnapshot(ctx context.Context) ([]metrics.PoolRow, error) {
	var rows []metrics.PoolRow
	err := p.Database.DB.WithContext(ctx).
		Model(&models.UserUTXO{}).
		Select("basket_name AS basket, utxo_status AS status, COUNT(*) AS count, SUM(satoshis) AS satoshis").
		Where("reserved_by_id IS NULL").
		Where("basket_name IN ?", []string{
			p.options.UTXOManagement.Throughput.PoolBasket,
			p.options.UTXOManagement.Throughput.ReserveBasket,
		}).
		Group("basket_name, utxo_status").
		Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to snapshot UTXO pool: %w", err)
	}
	return rows, nil
}

// Stop gracefully terminates the background broadcaster and releases related resources.
//
// The background broadcaster drains its event queue before Stop returns, waiting for the
// subscriber to read the backlog until ctx is done; cancelling ctx aborts that delivery.
// Once Stop returns nothing sends to the subscriber channel, so its owner may close it.
func (p *Provider) Stop(ctx context.Context) {
	p.actions.StopBackgroundBroadcaster(ctx)

	// After the background broadcaster (which submits broadcast results) and before the database.
	if p.groupCommit != nil {
		if err := p.groupCommit.Close(ctx); err != nil {
			p.logger.WarnContext(ctx, "Group commit did not drain cleanly", slog.Any("err", err))
		}
	}

	if p.unregisterPoolGauges != nil {
		p.unregisterPoolGauges()
	}

	if p.unregisterBroadcasterGauges != nil {
		p.unregisterBroadcasterGauges()
	}

	if err := p.Database.Close(); err != nil {
		p.logger.ErrorContext(context.Background(), "Failed to close database", slog.Any("err", err))
	}
}

func configureDatabase(logger *slog.Logger, dbConfig defs.Database, options *ProviderConfig) (*database.Database, error) {
	if options.GormDB != nil {
		return database.NewWithGorm(options.GormDB, logger), nil
	}

	db, err := database.NewDatabase(dbConfig, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create database: %w", err)
	}
	return db, nil
}

// Migrate migrates the storage and saves the settings.
func (p *Provider) Migrate(ctx context.Context, storageName, storageIdentityKey string) (string, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-Migrate", attribute.String("storageName", storageName))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	err = p.repo.Migrate(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to migrate: %w", err)
	}

	// TODO: what if p.Chain != Chain from DB?

	err = p.repo.SaveSettings(ctx, &wdk.TableSettings{
		StorageIdentityKey: storageIdentityKey,
		StorageName:        storageName,
		Chain:              p.Chain,
		MaxOutputScript:    DefaultMaxScriptLength,
	})
	if err != nil {
		return "", fmt.Errorf("failed to save settings: %w", err)
	}

	// NOTE: GORM automigrate does not support db versioning
	// from-kt: In TS version I can't find any usage of returned version
	version := "auto-migrated"

	return version, nil
}

// MakeAvailable reads the settings and makes them available.
func (p *Provider) MakeAvailable(ctx context.Context) (*wdk.TableSettings, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-MakeAvailable")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	settings, err := p.repo.ReadSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read settings: %w", err)
	}

	return settings, nil
}

// SetActive updates the active storage identity key for the authenticated user.
// Returns an error if the user is not authorized or the update fails.
func (p *Provider) SetActive(ctx context.Context, auth wdk.AuthID, newActiveStorageIdentityKey string) error {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-SetActive", attribute.String("NewActiveStorageIdentityKey", newActiveStorageIdentityKey))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil {
		return ErrAuthorization
	}

	err = p.repo.UpdateUser(ctx, &entity.UserUpdateSpecification{
		ID:            *auth.UserID,
		ActiveStorage: to.Ptr(newActiveStorageIdentityKey),
	})
	if err != nil {
		return fmt.Errorf("failed to update user active storage: %w", err)
	}

	return nil
}

// InsertCertificateAuth inserts certificate to the database for authenticated user
func (p *Provider) InsertCertificateAuth(ctx context.Context, auth wdk.AuthID, certificate *wdk.TableCertificateX) (uint, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-InsertCertificateAuth")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil || string(certificate.Subject) != auth.IdentityKey {
		return 0, ErrAuthorization
	}

	err = validate.TableCertificateX(certificate)
	if err != nil {
		return 0, fmt.Errorf("invalid insertCertificateAuth args: %w", err)
	}

	certModel := &models.Certificate{
		Type:               string(certificate.Type),
		SerialNumber:       string(certificate.SerialNumber),
		Certifier:          string(certificate.Certifier),
		Subject:            string(certificate.Subject),
		RevocationOutpoint: string(certificate.RevocationOutpoint),
		Signature:          string(certificate.Signature),

		UserID:            *auth.UserID,
		CertificateFields: slices.Map(certificate.Fields, tableCertificateXFieldsToModelFields(*auth.UserID)),
	}

	if certificate.Verifier != nil {
		certModel.Verifier = string(*certificate.Verifier)
	}

	id, err := p.repo.CreateCertificate(ctx, certModel)
	if err != nil {
		return 0, fmt.Errorf("failed to create certificate: %w", err)
	}

	return id, nil
}

// RelinquishCertificate will relinquish existing certificate
func (p *Provider) RelinquishCertificate(ctx context.Context, auth wdk.AuthID, args wdk.RelinquishCertificateArgs) error {
	_, err := p.RelinquishCertificateCount(ctx, auth, args)
	return err
}

// RelinquishCertificateCount reports rows from the same update that persists the deletion.
func (p *Provider) RelinquishCertificateCount(ctx context.Context, auth wdk.AuthID, args wdk.RelinquishCertificateArgs) (int64, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-RelinquishCertificate", attribute.String("SerialNumber", string(args.SerialNumber)))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil {
		return 0, ErrAuthorization
	}

	err = validate.RelinquishCertificateArgs(&args)
	if err != nil {
		return 0, fmt.Errorf("invalid relinquishCertificate args: %w", err)
	}

	count, err := p.repo.DeleteCertificate(ctx, *auth.UserID, args)
	if err != nil {
		return 0, fmt.Errorf("failed to relinquish certificate: %w", err)
	}

	return count, nil
}

// ListCertificates will list certificates with provided args
func (p *Provider) ListCertificates(ctx context.Context, auth wdk.AuthID, args wdk.ListCertificatesArgs) (*wdk.ListCertificatesResult, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-ListCertificates")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil {
		return nil, ErrAuthorization
	}

	err = validate.ListCertificatesArgs(&args)
	if err != nil {
		return nil, fmt.Errorf("invalid listCertificates args: %w", err)
	}

	query := p.CertifierEntity().Read().
		Paged(must.ConvertToIntFromUnsigned(args.Limit), must.ConvertToIntFromUnsigned(args.Offset), false).
		UserID().
		Equals(*auth.UserID)

	if len(args.Types) > 0 {
		query = query.Type().In(slices.Map(args.Types, to.String)...)
	}
	if len(args.Certifiers) > 0 {
		query = query.Certifier().In(slices.Map(args.Certifiers, to.String)...)
	}
	if args.SerialNumber != nil {
		query = query.SerialNumber().Like(string(*args.SerialNumber))
	}
	if args.Subject != nil {
		query = query.Subject().Like(string(*args.Subject))
	}
	if args.RevocationOutpoint != nil {
		query = query.RevocationOutpoint().Like(string(*args.RevocationOutpoint))
	}
	if args.Signature != nil {
		query = query.Signature().Like(string(*args.Signature))
	}

	certsCount, err := query.Count(ctx)
	if err != nil {
		return nil, fmt.Errorf("error during counting certificates action: %w", err)
	}

	certEntities, err := query.Find(ctx)
	if err != nil {
		return nil, fmt.Errorf("error during listing certificates action: %w", err)
	}

	totalCertificates, err := to.UInt(certsCount)
	if err != nil {
		return nil, fmt.Errorf("error during parsing total count of certificates: %w", err)
	}

	certificateResults := make([]*wdk.CertificateResult, 0, len(certEntities))
	for _, model := range certEntities {
		certificateResult, err := certModelToResult(model)
		if err != nil {
			return nil, fmt.Errorf("failed to convert certificate entity to wdk.CertificateResult: %w", err)
		}

		certificateResults = append(certificateResults, certificateResult)
	}

	result := &wdk.ListCertificatesResult{
		TotalCertificates: primitives.PositiveInteger(totalCertificates),
		Certificates:      certificateResults,
	}

	return result, nil
}

// FindOrInsertUser will find user by their identityKey or inserts a new one if not found
func (p *Provider) FindOrInsertUser(ctx context.Context, identityKey string) (*wdk.FindOrInsertUserResponse, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-FindOrInsertUser", attribute.String("IdentityKey", identityKey))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	user, err := p.repo.FindUser(ctx, identityKey)
	if err != nil {
		return nil, fmt.Errorf("failed to find user: %w", err)
	}
	if user != nil {
		return &wdk.FindOrInsertUserResponse{
			User:  *user.ToWDK(),
			IsNew: false,
		}, nil
	}

	settings, err := p.repo.ReadSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read settings: %w", err)
	}

	user, err = p.repo.CreateUser(
		ctx,
		identityKey,
		settings.StorageIdentityKey,
		p.seedBaskets()...,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to insert user: %w", err)
	}

	// A zero ID means CreateUser hit the identity_key conflict (DoNothing): a
	// concurrent caller won the find-then-create race and already committed this
	// user. Re-read the existing row and report it as not-new.
	if user.ID == 0 {
		user, err = p.repo.FindUser(ctx, identityKey)
		if err != nil {
			return nil, fmt.Errorf("failed to find user after insert conflict: %w", err)
		}
		if user == nil {
			return nil, fmt.Errorf("user %q not found after insert conflict", identityKey)
		}

		return &wdk.FindOrInsertUserResponse{
			User:  *user.ToWDK(),
			IsNew: false,
		}, nil
	}

	return &wdk.FindOrInsertUserResponse{
		User:  *user.ToWDK(),
		IsNew: true,
	}, nil
}

// seedBaskets returns the basket configurations every new user is created
// with: the default change basket, plus — under the throughput strategy — the
// fuel basket (min value = denomination, desired = target pool size, both
// informational since throughput funding bypasses the change heuristics) and
// the reserve basket (0/0, like other non-change baskets).
func (p *Provider) seedBaskets() []wdk.BasketConfiguration {
	baskets := make([]wdk.BasketConfiguration, 0, 3)
	baskets = append(baskets, *p.defaultChangeBasket.Load())
	if !p.options.UTXOManagement.Enabled() {
		return baskets
	}

	throughput := &p.options.UTXOManagement.Throughput
	targetPool := throughput.TargetPool()
	desired := int64(math.MaxInt64)
	if targetPool <= math.MaxInt64 {
		desired = int64(targetPool)
	}

	return append(
		baskets,
		wdk.BasketConfiguration{
			Name:                    primitives.StringUnder300(throughput.PoolBasket),
			NumberOfDesiredUTXOs:    desired,
			MinimumDesiredUTXOValue: p.fuelDenomination,
		},
		wdk.BasketConfiguration{
			Name:                    primitives.StringUnder300(throughput.ReserveBasket),
			NumberOfDesiredUTXOs:    wdk.NonChangeBasketConfiguration.NumberOfDesiredUTXOs,
			MinimumDesiredUTXOValue: wdk.NonChangeBasketConfiguration.MinimumDesiredUTXOValue,
		},
	)
}

// SetDefaultChangeBasket updates the basket configuration used when creating new users.
// Takes effect on the next FindOrInsertUser call for a new user. Existing users are unaffected;
// use UpdateChangeBasket to update a specific user's basket.
func (p *Provider) SetDefaultChangeBasket(cfg wdk.BasketConfiguration) {
	p.defaultChangeBasket.Store(&cfg)
}

// SetMaxChangeOutputsPerTx updates the per-transaction change output cap at runtime.
// Takes effect on the next CreateAction call for any user.
// Has no effect when a custom Funder was provided via WithFunder.
func (p *Provider) SetMaxChangeOutputsPerTx(n uint64) {
	if p.tunableFunder != nil {
		p.tunableFunder.SetMaxChangeOutputsPerTx(n)
	}
}

// UpdateChangeBasket updates the change basket configuration for a specific user.
// Takes effect on the next CreateAction call for that user.
func (p *Provider) UpdateChangeBasket(ctx context.Context, identityKey string, cfg wdk.BasketConfiguration) error {
	user, err := p.repo.FindUser(ctx, identityKey)
	if err != nil {
		return fmt.Errorf("failed to find user: %w", err)
	}
	if user == nil {
		return fmt.Errorf("user not found: %s", identityKey)
	}

	cfg.Name = wdk.BasketNameForChange
	if err = validate.ValidBasketConfiguration(&cfg); err != nil {
		return fmt.Errorf("invalid change basket configuration: %w", err)
	}

	_, err = p.repo.UpsertOutputBasket(ctx, user.ID, cfg)
	if err != nil {
		return fmt.Errorf("failed to update change basket: %w", err)
	}
	return nil
}

// CreateAction Storage level processing for wallet `createAction`.
func (p *Provider) CreateAction(ctx context.Context, auth wdk.AuthID, args wdk.ValidCreateActionArgs) (*wdk.StorageCreateActionResult, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-CreateAction")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	p.logger.DebugContext(ctx, "Validating createAction args")

	if auth.UserID == nil {
		return nil, ErrAuthorization
	}
	if err = validate.ValidCreateActionArgs(&args); err != nil {
		return nil, fmt.Errorf("invalid createAction args: %w", err)
	}

	p.logger.InfoContext(
		ctx, "Starting CreateAction process",
		logging.UserID(auth.UserID),
		slog.String("description", string(args.Description)),
		slog.Int("outputCount", len(args.Outputs)),
		slog.Int("inputCount", len(args.Inputs)),
		slog.Bool("isSignAction", args.IsSignAction),
	)

	res, err := p.actions.Create(ctx, *auth.UserID, actions.FromValidCreateActionArgs(&args))
	if err != nil {
		p.logger.DebugContext(
			ctx, "CreateAction completed with error",
			logging.UserID(auth.UserID),
			slog.String("description", string(args.Description)),
		)
		return nil, fmt.Errorf("failed to process createAction: %w", err)
	}

	p.logger.InfoContext(
		ctx, "CreateAction completed successfully",
		logging.UserID(auth.UserID),
		logging.Reference(res.Reference),
		slog.String("description", string(args.Description)),
		slog.Int("resultOutputCount", len(res.Outputs)),
		slog.Int("resultInputCount", len(res.Inputs)),
	)

	return res, nil
}

// InternalizeAction Storage level processing for wallet `internalizeAction`.
func (p *Provider) InternalizeAction(ctx context.Context, auth wdk.AuthID, args wdk.InternalizeActionArgs) (*wdk.InternalizeActionResult, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-InternalizeAction")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil {
		return nil, ErrAuthorization
	}
	if err = validate.ValidInternalizeActionArgs(&args); err != nil {
		return nil, fmt.Errorf("invalid internalizeAction args: %w", err)
	}

	res, err := p.actions.Internalize(ctx, *auth.UserID, &args)
	if err != nil {
		return nil, fmt.Errorf("failed to process internalizeAction: %w", err)
	}
	return res, nil
}

// ProcessAction Storage level processing for wallet `processAction`.
func (p *Provider) ProcessAction(ctx context.Context, auth wdk.AuthID, args wdk.ProcessActionArgs) (*wdk.ProcessActionResult, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-ProcessAction")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil {
		return nil, ErrAuthorization
	}
	if err = validate.ProcessActionArgs(&args); err != nil {
		err = fmt.Errorf("invalid processAction args: %w", err)
		// The action referenced here was created by an earlier CreateAction and still holds
		// its reserved inputs. Nothing was processed, so release them right away.
		p.actions.ReleaseUnprocessedAction(ctx, *auth.UserID, &args, err)
		return nil, err
	}

	res, err := p.actions.Process(ctx, *auth.UserID, &args)
	if err != nil {
		return nil, fmt.Errorf("failed to process processAction: %w", err)
	}
	return res, nil
}

// AbortAction aborts an action by its reference for the authenticated user.
func (p *Provider) AbortAction(ctx context.Context, auth wdk.AuthID, args wdk.AbortActionArgs) (*wdk.AbortActionResult, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-AbortAction")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil {
		return nil, ErrAuthorization
	}

	if err = validate.ValidAbortActionArgs(&args); err != nil {
		return nil, fmt.Errorf("invalid abortActionArgs args: %w", err)
	}

	result, err := p.actions.AbortAction(ctx, *auth.UserID, &args)
	if err != nil {
		return nil, fmt.Errorf("failed to abort action: %w", err)
	}
	return result, nil
}

// SynchronizeTransactionStatuses synchronizes the statuses of tracked transactions with the current network state.
func (p *Provider) SynchronizeTransactionStatuses(ctx context.Context) ([]wdk.TxSynchronizedStatus, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-SynchronizeTransactionStatuses")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	results, err := p.actions.SynchronizeTxStatuses(ctx)
	if err != nil {
		// Results are returned alongside the error: they are already committed and must be published.
		return results, fmt.Errorf("failed to synchronize transaction statuses: %w", err)
	}
	return results, nil
}

// SendWaitingTransactions tries to broadcast transactions that are waiting to be sent
func (p *Provider) SendWaitingTransactions(ctx context.Context, minTransactionAge time.Duration) (*wdk.ProcessActionResult, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-SendWaitingTransactions")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	results, err := p.actions.SendWaitingTransactions(ctx, minTransactionAge)
	if err != nil {
		// Preserve the assembled results even when some batches hard-failed: the per-batch errors
		// are aggregated (joined) into err, but the results for the batches that DID succeed are
		// still returned so callers can act on them (continue-on-error contract).
		err = fmt.Errorf("failed to send waiting transactions: %w", err)
		return results, err
	}
	return results, nil
}

// AbortAbandoned marks transactions as failed if they have been unprocessed for longer than the specified minimum age.
func (p *Provider) AbortAbandoned(ctx context.Context) error {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-AbortAbandoned")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	seconds, err := to.Int(p.options.FailAbandonedConfig.MinTransactionAgeSeconds)
	if err != nil {
		return fmt.Errorf("invalid FailAbandonedConfig.MinTransactionAgeSeconds: %w", err)
	}
	minTransactionAge := time.Duration(seconds) * time.Second

	err = p.actions.AbortAbandoned(ctx, minTransactionAge)
	if err != nil {
		return fmt.Errorf("failed to fail abandoned transactions: %w", err)
	}
	return nil
}

// UnFail finds transactions marked as failed and rechecks if they are on-chain; if so, it updates their state.
func (p *Provider) UnFail(ctx context.Context) error {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-UnFail")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if err = p.actions.UnFail(ctx); err != nil {
		return fmt.Errorf("failed to recheck failed transactions: %w", err)
	}
	return nil
}

// ListOutputs will list outputs with provided args
func (p *Provider) ListOutputs(ctx context.Context, auth wdk.AuthID, args wdk.ListOutputsArgs) (*wdk.ListOutputsResult, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-ListOutputs")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil {
		return nil, ErrAuthorization
	}

	if err = validate.ListOutputsArgs(&args); err != nil {
		return nil, fmt.Errorf("invalid listOutputs args: %w", err)
	}

	result, err := p.actions.ListOutputs(ctx, auth, &args)
	if err != nil {
		return nil, fmt.Errorf("failed to list outputs: %w", err)
	}
	return result, nil
}

// GetBalance returns total spendable satoshis in the given basket for the authenticated user.
// Empty basket defaults to BasketNameForChange ("default").
func (p *Provider) GetBalance(ctx context.Context, auth wdk.AuthID, basket string) (balance uint64, err error) {
	ctx, span := tracing.StartTracing(
		ctx, "StorageProvider-GetBalance",
		attribute.String("basket", basket),
	)
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil {
		return 0, ErrAuthorization
	}

	if basket == "" {
		basket = wdk.BasketNameForChange
	}

	balance, err = p.actions.GetBalance(ctx, *auth.UserID, basket)
	if err != nil {
		return 0, fmt.Errorf("failed to get balance: %w", err)
	}
	return balance, nil
}

// RelinquishOutput removes a specified output from a basket
func (p *Provider) RelinquishOutput(ctx context.Context, auth wdk.AuthID, args wdk.RelinquishOutputArgs) error {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-RelinquishOutput")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	logger := p.logger.With(
		logging.UserID(auth.UserID),
		slog.String("output", args.Output),
		slog.String("basket", args.Basket),
	)
	logger.DebugContext(ctx, "Validating relinquishOutput args")
	if auth.UserID == nil {
		return ErrAuthorization
	}

	if err = validate.ValidRelinquishOutputArgs(&args); err != nil {
		return fmt.Errorf("invalid relinquishOutput args: %w", err)
	}

	logger.DebugContext(ctx, "Extracting txID and vout from output")
	txID, vout := primitives.OutpointString(args.Output).MustGet()

	var basketName *string
	if args.Basket != "" {
		basketName = &args.Basket
	}

	logger.InfoContext(
		ctx, "Starting RelinquishOutput process",
		slog.String("txID", txID),
		slog.Int("vout", int(vout)),
	)
	err = p.repo.UnlinkOutputFromBasketByOutpoint(ctx, *auth.UserID, basketName, wdk.OutPoint{TxID: txID, Vout: vout})
	if err != nil {
		return fmt.Errorf("failed to relinquish output: %w", err)
	}

	logger.InfoContext(
		ctx, "RelinquishOutput completed successfully",
		slog.String("txID", txID),
		slog.Int("vout", int(vout)),
	)
	return nil
}

// ConfigureBasket validates and updates the basket configuration for the authorized user in the repository.
// Returns an error if the user is unauthorized, input is invalid, or the update fails.
// NOTE: For "change basket" use wdk.BasketNameForChange ("default") as the basket name.
func (p *Provider) ConfigureBasket(ctx context.Context, auth wdk.AuthID, args wdk.BasketConfiguration) error {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-ConfigureBasket")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil {
		return ErrAuthorization
	}

	if err = validate.ValidBasketConfiguration(&args); err != nil {
		return fmt.Errorf("invalid basket configuration: %w", err)
	}

	_, err = p.repo.UpsertOutputBasket(ctx, *auth.UserID, args)
	if err != nil {
		return fmt.Errorf("failed to update basket configuration: %w", err)
	}
	return nil
}

// ListActions will list actions with provided args
// It returns a paginated list of actions for the authenticated user.
// The result includes the total number of actions and the actions themselves.
// If spec-op label present, route to dedicated ListFailedActions.
func (p *Provider) ListActions(ctx context.Context, auth wdk.AuthID, args wdk.ListActionsArgs) (*wdk.ListActionsResult, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-ListActions")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil {
		return nil, ErrAuthorization
	}

	var hasSpecOp bool
	var hasUnfail bool
	filtered := make([]primitives.StringUnder300, 0, len(args.Labels))
	for _, l := range args.Labels {
		s := string(l)
		if specops.IsListActionsSpecOp(s) {
			hasSpecOp = true
			continue
		}
		if s == string(wdk.TxStatusUnfail) {
			hasUnfail = true
			continue
		}
		filtered = append(filtered, l)
	}

	if hasSpecOp {
		failedArgs := wdk.ListFailedActionsArgs{
			Unfail:                           to.Ptr(primitives.BooleanDefaultFalse(hasUnfail)),
			Limit:                            args.Limit,
			Offset:                           args.Offset,
			SeekPermission:                   args.SeekPermission,
			IncludeInputs:                    args.IncludeInputs,
			IncludeOutputs:                   args.IncludeOutputs,
			IncludeLabels:                    args.IncludeLabels,
			IncludeInputSourceLockingScripts: args.IncludeInputSourceLockingScripts,
			IncludeInputUnlockingScripts:     args.IncludeInputUnlockingScripts,
			IncludeOutputLockingScripts:      args.IncludeOutputLockingScripts,
			LabelQueryMode:                   args.LabelQueryMode,
		}

		if err = validate.ListFailedActionsArgs(&failedArgs); err != nil {
			return nil, fmt.Errorf("invalid listFailedActions args: %w", err)
		}
		var result *wdk.ListActionsResult
		result, err = p.actions.ListFailedActions(ctx, auth, &failedArgs)
		if err != nil {
			return nil, fmt.Errorf("failed to list failed actions: %w", err)
		}
		return result, nil
	}

	args.Labels = filtered
	if err = validate.ListActionsArgs(&args); err != nil {
		return nil, fmt.Errorf("invalid listActions args: %w", err)
	}

	result, err := p.actions.ListActions(ctx, auth, &args)
	if err != nil {
		return nil, fmt.Errorf("failed to list actions: %w", err)
	}
	return result, nil
}

// GetSyncChunk retrieves a sync chunk based on the provided arguments.
// It returns the requested sync chunk or an error if retrieval fails.
func (p *Provider) GetSyncChunk(ctx context.Context, args wdk.RequestSyncChunkArgs) (*wdk.SyncChunk, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-GetSyncChunk")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	settings, err := p.repo.ReadSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read settings: %w", err)
	}

	if settings.StorageIdentityKey != args.FromStorageIdentityKey {
		return nil, fmt.Errorf("fromStorageIdentityKey %s does not match the storage identity key %s", args.FromStorageIdentityKey, settings.StorageIdentityKey)
	}

	if err = validate.ValidRequestSyncChunkArgs(&args); err != nil {
		return nil, fmt.Errorf("invalid requestSyncChunk args: %w", err)
	}

	chunk, err := sync.NewGetSyncChunkAction(p.logger, p.repo, &args).Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get sync chunk: %w", err)
	}
	return chunk, nil
}

// FindOrInsertSyncStateAuth finds or inserts a sync state for the given user, storage identity key, and storage name.
func (p *Provider) FindOrInsertSyncStateAuth(ctx context.Context, auth wdk.AuthID, storageIdentityKey, storageName string) (*wdk.FindOrInsertSyncStateAuthResponse, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-FindOrInsertSyncStateAuth", attribute.String("StorageIdentityKey", storageIdentityKey), attribute.String("StorageName", storageName))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil {
		return nil, ErrAuthorization
	}

	action := sync.NewFindOrInsertSyncState(p.repo, p.options.Randomizer, *auth.UserID, storageIdentityKey, storageName)
	syncStateResponse, err := action.FindOrInsertSyncState(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to find or insert sync state: %w", err)
	}

	return syncStateResponse, nil
}

// ProcessSyncChunk validates arguments and processes a synchronization chunk, returning the processing result or an error.
func (p *Provider) ProcessSyncChunk(ctx context.Context, args wdk.RequestSyncChunkArgs, chunk *wdk.SyncChunk) (*wdk.ProcessSyncChunkResult, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-ProcessSyncChunk")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	err = validate.ValidRequestSyncChunkArgs(&args)
	if err != nil {
		return nil, fmt.Errorf("invalid requestSyncChunk args: %w", err)
	}

	user, err := p.repo.FindUser(ctx, args.IdentityKey)
	if err != nil {
		return nil, fmt.Errorf("failed to find user: %w", err)
	}

	if user == nil {
		return nil, fmt.Errorf("user with identity key %s not found", args.IdentityKey)
	}

	result, err := sync.NewChunkProcessor(ctx, p.logger, p.repo, chunk, &args, user).Process()
	if err != nil {
		return nil, fmt.Errorf("failed to process chunk: %w", err)
	}

	return result, nil
}

// GetBeefForTransaction retrieves beef data for a transaction by txID, considering the given context and options.
// Returns the transaction beef structure or an error if retrieval fails.
func (p *Provider) GetBeefForTransaction(ctx context.Context, txID string, options wdk.StorageGetBeefOptions) (*transaction.Beef, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-GetBeefForTransaction")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	beef, err := p.actions.GetBeef(ctx, txID, options)
	if err != nil {
		return nil, fmt.Errorf("failed to get beef for transaction %s: %w", txID, err)
	}

	return beef, nil
}

// CommissionEntity returns a Commission interface for querying and filtering Commission records in the storage provider.
func (p *Provider) CommissionEntity() crud.Commission {
	return crud.NewCommission(p.repo.Commission)
}

// KnownTxEntity returns an accessor to perform read operations on known transactions in the underlying repository.
func (p *Provider) KnownTxEntity() crud.KnownTx {
	return crud.NewKnownTx(p.repo.KnownTx)
}

// TransactionEntity returns an accessor to perform read and update operations on transactions in the underlying repository.
func (p *Provider) TransactionEntity() crud.Transaction {
	return crud.NewTransaction(p.repo.Transactions)
}

// UserEntity returns a User interface for querying and filtering user records in the storage provider.
func (p *Provider) UserEntity() crud.User {
	return crud.NewUser(p.repo.Users)
}

// OutputBasketsEntity returns an accessor to perform read and write operations on output baskets in the underlying repository.
func (p *Provider) OutputBasketsEntity() crud.OutputBasket {
	return crud.NewOutputBasket(p.repo.OutputBaskets)
}

// OutputsEntity returns an accessor to perform read and write operations on outputs in the underlying repository.
func (p *Provider) OutputsEntity() crud.Output {
	return crud.NewOutput(p.repo.Outputs)
}

// TxNoteEntity returns a TxNote interface for querying and filtering TxNote records in the storage provider.
func (p *Provider) TxNoteEntity() crud.TxNote {
	return crud.NewTxNote(p.repo.TxNotes)
}

// UserUTXOEntity returns a UserUTXO interface for querying and filtering UserUTXO records in the storage provider.
func (p *Provider) UserUTXOEntity() crud.UserUTXO {
	return crud.NewUserUTXO(p.repo.UserUTXOs)
}

// CertifierEntity returns a Certifier interface for querying distinct certifiers in the storage provider.
func (p *Provider) CertifierEntity() crud.Certifier {
	return crud.NewCertificate(p.repo.Certificates)
}

// FindOutputBasketsAuth finds output baskets for the authenticated user based on the provided filters.
func (p *Provider) FindOutputBasketsAuth(ctx context.Context, auth wdk.AuthID, filters wdk.FindOutputBasketsArgs) (wdk.TableOutputBaskets, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-FindOutputBasketsAuth")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil || (filters.UserID != nil && *filters.UserID != *auth.UserID) {
		return nil, ErrAuthorization
	}

	query := p.OutputBasketsEntity().Read().
		UserID().Equals(*auth.UserID)

	if filters.Name != nil {
		query = query.Name().Equals(*filters.Name)
	}
	if filters.MinimumDesiredUTXOValue != nil {
		query = query.MinimumDesiredUTXOValue().Equals(*filters.MinimumDesiredUTXOValue)
	}
	if filters.NumberOfDesiredUTXOs != nil {
		query = query.NumberOfDesiredUTXOs().Equals(*filters.NumberOfDesiredUTXOs)
	}

	entities, err := query.Find(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to find output baskets: %w", err)
	}

	return slices.Map(entities, func(b *entity.OutputBasket) wdk.TableOutputBasket {
		return *b.ToWDK()
	}), nil
}

// FindOutputsAuth finds outputs for the authenticated user based on the provided filters.
func (p *Provider) FindOutputsAuth(ctx context.Context, auth wdk.AuthID, filters wdk.FindOutputsArgs) (wdk.TableOutputs, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-FindOutputsAuth")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil || (filters.UserID != nil && *filters.UserID != *auth.UserID) {
		return nil, ErrAuthorization
	}

	query := p.OutputsEntity().Read().
		UserID().Equals(*auth.UserID)

	var finder crud.OutputReadOperations

	if filters.OutputID != nil {
		finder = query.ID(*filters.OutputID)
	} else {
		if len(filters.TxStatus) > 0 {
			query = query.TxStatus().In(filters.TxStatus...)
		}

		if filters.Satoshis != nil {
			query = query.Satoshis().Equals(*filters.Satoshis)
		}

		if filters.TransactionID != nil {
			query = query.TransactionID().Equals(*filters.TransactionID)
		}

		if filters.TxID != nil {
			query = query.TxID().Equals(*filters.TxID)
		}

		if filters.Change != nil {
			query = query.Change().Equals(*filters.Change)
		}

		if filters.Vout != nil {
			query = query.Vout().Equals(*filters.Vout)
		}

		if filters.Spendable != nil {
			query = query.Spendable().Equals(*filters.Spendable)
		}

		finder = query
	}

	entities, err := finder.Find(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to find outputs: %w", err)
	}

	return slices.Map(entities, func(o *entity.Output) wdk.TableOutput {
		return *o.ToWDK()
	}), nil
}

// HandleReorg invalidates merkle proofs for transactions in orphaned blocks.
// This is called when a blockchain reorganization is detected.
func (p *Provider) HandleReorg(ctx context.Context, orphanedBlockHashes []string) error {
	var err error

	ctx, span := tracing.StartTracing(ctx, "StorageProvider-HandleReorg",
		attribute.Int("orphaned_blocks", len(orphanedBlockHashes)))
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if len(orphanedBlockHashes) == 0 {
		return nil
	}

	affected, err := p.repo.InvalidateMerkleProofsByBlockHash(ctx, orphanedBlockHashes)
	if err != nil {
		return fmt.Errorf("failed to invalidate merkle proofs for reorg: %w", err)
	}

	p.logger.InfoContext(
		ctx, "Handled reorg - invalidated merkle proofs",
		"orphaned_blocks", len(orphanedBlockHashes),
		"affected_transactions", affected,
	)

	return nil
}

// ListTransactions retrieves a list of transactions with their status updates for the authenticated user.
// It fetches transactions from the KnownTx table and converts them to CurrentTxStatus format.
func (p *Provider) ListTransactions(ctx context.Context, auth wdk.AuthID, args wdk.ListTransactionsArgs) (*wdk.ListTransactionsResult, error) {
	var err error
	ctx, span := tracing.StartTracing(ctx, "StorageProvider-ListTransactions")
	defer func() {
		tracing.EndTracing(span, err)
	}()

	if auth.UserID == nil {
		return nil, ErrAuthorization
	}

	hasTxIDsFilter := len(args.TxIDs) > 0

	txQuery := p.TransactionEntity().Read().UserID().Equals(*auth.UserID)

	if hasTxIDsFilter {
		txQuery = txQuery.TxID().In(args.TxIDs...)
	}

	if len(args.Labels) > 0 {
		if args.LabelQueryMode == defs.QueryModeAll {
			txQuery = txQuery.Labels().ContainAll(args.Labels...)
		} else {
			txQuery = txQuery.Labels().ContainAny(args.Labels...)
		}
	}

	userTxs, txErr := txQuery.Find(ctx)
	if txErr != nil {
		return nil, fmt.Errorf("error finding transactions: %w", txErr)
	}

	if len(userTxs) == 0 {
		return &wdk.ListTransactionsResult{
			TotalTransactions: 0,
			Transactions:      []wdk.CurrentTxStatus{},
		}, nil
	}

	txStatusMap := make(map[string]wdk.TxStatus, len(userTxs))
	txReferenceMap := make(map[string]string, len(userTxs))
	txIDs := make([]string, 0, len(userTxs))
	for _, tx := range userTxs {
		if tx.TxID != nil {
			txIDs = append(txIDs, *tx.TxID)
			txStatusMap[*tx.TxID] = tx.Status
			txReferenceMap[*tx.TxID] = tx.Reference
		}
	}

	// A failed or aborted Transaction is reported with that status whatever its KnownTx
	// status is (see localStatusOverride), so the Status filter matches it on that status,
	// and every other transaction on its KnownTx status.
	knownTxIDs := txIDs
	if args.Status != nil {
		knownTxIDs = make([]string, 0, len(txIDs))
		for _, txID := range txIDs {
			override, overridden := localStatusOverride(txStatusMap[txID])
			if (overridden && override == *args.Status) || (!overridden && !isLocalStatusOverride(*args.Status)) {
				knownTxIDs = append(knownTxIDs, txID)
			}
		}
	}

	if len(knownTxIDs) == 0 {
		// No signed transaction (that matches the Status filter), but a locally-terminal
		// one (aborted before it was ever signed) still has to be reported - see
		// localOnlyTerminalTxs.
		localOnly := localOnlyTerminalTxs(userTxs, nil, args)
		return &wdk.ListTransactionsResult{
			TotalTransactions: primitives.PositiveInteger(uint64(len(localOnly))),
			Transactions:      localOnly,
		}, nil
	}

	query := p.KnownTxEntity().Read().Paged(must.ConvertToIntFromUnsigned(args.Limit), must.ConvertToIntFromUnsigned(args.Offset), false)

	if args.Status != nil && !isLocalStatusOverride(*args.Status) {
		query = query.Status().In(args.Status.ProvenTxReqStatuses()...)
	}
	if args.BroadcasterStatus != nil {
		query = query.BroadcasterStatus().Equals(*args.BroadcasterStatus)
	}

	filtered := query.TxIDs(knownTxIDs...)

	knownTxs, err := filtered.Find(ctx)
	if err != nil {
		return nil, fmt.Errorf("error listing transactions: %w", err)
	}

	count, err := filtered.Count(ctx)
	if err != nil {
		return nil, fmt.Errorf("error counting transactions: %w", err)
	}
	totalCount := must.ConvertToUInt64(count)

	txLabelsMap, err := p.repo.GetLabelsForTxIDs(ctx, txIDs)
	if err != nil {
		return nil, fmt.Errorf("error fetching labels for transactions: %w", err)
	}

	transactions := make([]wdk.CurrentTxStatus, 0, len(knownTxs))
	reported := make(map[string]struct{}, len(knownTxs))
	for _, ktx := range knownTxs {
		status := ktx.Status.ToStandardizedStatus()
		if override, ok := localStatusOverride(txStatusMap[ktx.TxID]); ok {
			status = override
		}

		txUpdate := wdk.CurrentTxStatus{
			TxID:              ktx.TxID,
			Status:            status,
			BroadcasterStatus: ktx.BroadcasterStatus,
			Labels:            txLabelsMap[ktx.TxID],
		}

		if ref, ok := txReferenceMap[ktx.TxID]; ok {
			txUpdate.Reference = ref
		}

		if ktx.BlockHash != nil {
			txUpdate.BlockHash = *ktx.BlockHash
		}
		if ktx.BlockHeight != nil {
			txUpdate.BlockHeight = *ktx.BlockHeight
		}
		if ktx.MerkleRoot != nil {
			txUpdate.MerkleRoot = *ktx.MerkleRoot
		}
		if len(ktx.MerklePath) > 0 {
			merklePath, parseErr := transaction.NewMerklePathFromBinary(ktx.MerklePath)
			if parseErr == nil {
				txUpdate.MerklePath = merklePath
			}
		}

		transactions = append(transactions, txUpdate)

		reported[ktx.TxID] = struct{}{}
	}

	// A transaction aborted before it was ever signed has no KnownTx row at all, so
	// the query above cannot see it. Append those separately; otherwise an aborted
	// action is indistinguishable from one that never existed.
	localOnly := localOnlyTerminalTxs(userTxs, reported, args)
	transactions = append(transactions, localOnly...)
	totalCount += uint64(len(localOnly))

	return &wdk.ListTransactionsResult{
		TotalTransactions: primitives.PositiveInteger(totalCount),
		Transactions:      transactions,
	}, nil
}

// localOnlyTerminalTxs reports the user transactions that reached a terminal local
// status without leaving a KnownTx row behind.
//
// ListTransactions is driven by KnownTx, which only gains a row once a transaction is
// signed and spent. AbortAction, the fail_abandoned sweep and a canceled ProcessAction
// can all mark a Transaction 'aborted' before that ever happens, and the same is true of
// 'failed'. Such a transaction would otherwise be missing from the result entirely -
// which callers using ListTransactions for idempotency cannot distinguish from a
// transaction that was never created, even though the two demand opposite responses:
// an aborted action has had its inputs released and is safe to rebuild and retry.
//
// Only terminal statuses are surfaced. In-flight local states (unsigned, nosend) are
// deliberately left out so the reported set stays the transactions the caller can act
// on. When args.Status is set, only the transactions reported with that status are
// added. When args.BroadcasterStatus is set nothing is added: no broadcaster status is
// stored for a transaction without a KnownTx row.
//
// TxID is empty for a transaction aborted before signing, since none was ever assigned;
// callers match those on Reference.
func localOnlyTerminalTxs(userTxs []*entity.Transaction, reported map[string]struct{}, args wdk.ListTransactionsArgs) []wdk.CurrentTxStatus {
	if args.BroadcasterStatus != nil {
		return nil
	}

	localOnly := make([]wdk.CurrentTxStatus, 0)
	for _, tx := range userTxs {
		// Uses the override applied to the KnownTx-backed rows above rather than
		// TxStatus.ToStandardizedStatus(), which maps 'failed' to InvalidTx. Both halves
		// of a single result set must label the same local status the same way.
		status, ok := localStatusOverride(tx.Status)
		if !ok || (args.Status != nil && status != *args.Status) {
			continue
		}

		txID := ""
		if tx.TxID != nil {
			if _, ok := reported[*tx.TxID]; ok {
				continue
			}
			txID = *tx.TxID
		}

		localOnly = append(localOnly, wdk.CurrentTxStatus{
			TxID:      txID,
			Status:    status,
			Reference: tx.Reference,
			Labels:    tx.Labels,
		})
	}

	return localOnly
}

// localStatusOverride returns the status ListTransactions reports for a transaction whose
// local status is terminal (failed, aborted) in place of the one its KnownTx maps to, and
// false for every other local status.
func localStatusOverride(status wdk.TxStatus) (wdk.StandardizedTxStatus, bool) {
	switch status { //nolint:exhaustive // only the terminal local statuses override the KnownTx-derived status
	case wdk.TxStatusFailed:
		return wdk.TxUpdateStatusFailed, true
	case wdk.TxStatusAborted:
		return wdk.TxUpdateStatusAborted, true
	default:
		return "", false
	}
}

// isLocalStatusOverride reports whether status is one that localStatusOverride returns,
// i.e. one that only a transaction's local status, never its KnownTx, is reported with.
func isLocalStatusOverride(status wdk.StandardizedTxStatus) bool {
	return status == wdk.TxUpdateStatusFailed || status == wdk.TxUpdateStatusAborted
}

// ProcessNewTip records a new chain tip received from chaintracks.
func (p *Provider) ProcessNewTip(ctx context.Context, height uint32, hash string) error {
	var err error

	ctx, span := tracing.StartTracing(
		ctx, "StorageProvider-ProcessNewTip",
		attribute.Int("height", int(height)),
		attribute.String("hash", hash),
	)
	defer func() {
		tracing.EndTracing(span, err)
	}()

	err = p.actions.RecordNewTip(ctx, height, hash)
	if err != nil {
		return fmt.Errorf("failed to record new tip: %w", err)
	}

	return nil
}

// ProcessExternalTxStatusUpdate applies a broadcaster-pushed lifecycle update
// (e.g. from the Arcade SSE stream) rather than one discovered by polling.
// Returns whether the tx is known to this storage, its reference and labels, and the
// synchronized statuses for any tx whose stored state changed. When the event changes
// nothing, the reference and labels are only looked up if resolveUnchanged is set.
// A failed apply for a known tx returns the error with a Known result that has no
// synchronized statuses, so the event can still be forwarded.
func (p *Provider) ProcessExternalTxStatusUpdate(ctx context.Context, ev wdk.BroadcastStatusEvent, resolveUnchanged bool) (*wdk.ExternalTxStatusUpdateResult, error) {
	var err error

	ctx, span := tracing.StartTracing(
		ctx, "StorageProvider-ProcessExternalTxStatusUpdate",
		attribute.String("txID", ev.TxID),
		attribute.String("status", ev.Status),
	)
	defer func() {
		tracing.EndTracing(span, err)
	}()

	results, err := p.actions.ProcessExternalTxStatusUpdate(ctx, ev, resolveUnchanged)
	if err != nil {
		return results, fmt.Errorf("failed to process external tx status update: %w", err)
	}

	return results, nil
}

// GetKeyValue reads a value from the key_value table for small instance state
// (e.g. the SSE replay cursor). Returns found=false when the key does not exist.
func (p *Provider) GetKeyValue(ctx context.Context, key string) ([]byte, bool, error) {
	value, found, err := p.repo.Get(ctx, key)
	if err != nil {
		return nil, false, fmt.Errorf("failed to get value for key %s: %w", key, err)
	}
	return value, found, nil
}

// SetKeyValue stores a value in the key_value table, overwriting any existing value.
func (p *Provider) SetKeyValue(ctx context.Context, key string, value []byte) error {
	if err := p.repo.Set(ctx, key, value); err != nil {
		return fmt.Errorf("failed to set value for key %s: %w", key, err)
	}
	return nil
}

// CompareAndSetActive changes only the previously observed owner's selection.
func (p *Provider) CompareAndSetActive(ctx context.Context, auth wdk.AuthID, expected, target string) (bool, error) {
	if auth.UserID == nil || *auth.UserID <= 0 || auth.IdentityKey == "" {
		return false, ErrAuthorization
	}
	if strings.TrimSpace(expected) == "" || strings.TrimSpace(target) == "" || len(expected) > 255 || len(target) > 255 {
		return false, fmt.Errorf("expected and target storage keys required")
	}
	changed, err := p.repo.CompareAndSetActive(ctx, *auth.UserID, auth.IdentityKey, expected, target)
	if err != nil {
		return false, fmt.Errorf("failed to change active storage: %w", err)
	}
	return changed, nil
}
