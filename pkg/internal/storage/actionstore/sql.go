package actionstore

import (
	"context"

	"gorm.io/gorm"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/funder"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/repo"
)

// SQL is the Writer backed by the GORM repositories the provider uses.
type SQL struct {
	Funder *funder.SQL
	Repos  *repo.Repositories
}

// FundAndSave runs build inside one database transaction. Funding selects and
// locks inputs through that transaction, and the built action is inserted with
// its outputs and input reservations before commit. Any error from build or the
// insert rolls the whole attempt back. A concurrent reservation of a selected
// input surfaces as wdk.ErrUTXOContention, which the caller may retry.
func (s SQL) FundAndSave(ctx context.Context, build Build) error {
	var verified repo.VerifiedBaskets
	txErr := s.Repos.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		verified, err = s.FundAndSaveInTx(ctx, tx, build)
		return err
	})
	if txErr != nil {
		return txErr
	}
	// The action and its baskets are committed now.
	s.Repos.RememberBaskets(verified)
	return nil
}

// FundAndSaveInTx runs build on a transaction the caller owns, such as a group commit batch. Pass
// the returned baskets to Repos.RememberBaskets only once tx has committed.
func (s SQL) FundAndSaveInTx(ctx context.Context, tx *gorm.DB, build Build) (repo.VerifiedBaskets, error) {
	action, err := build(func(args funder.FundArgs) (*funder.Result, error) {
		return s.Funder.FundWithConstraints(ctx, args, tx)
	})
	if err != nil {
		return nil, err
	}
	return s.Repos.CreateTransactionInTx(ctx, tx, action)
}
