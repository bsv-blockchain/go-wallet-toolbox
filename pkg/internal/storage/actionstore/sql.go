package actionstore

import (
	"context"

	"gorm.io/gorm"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/funder"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/repo"
)

type SQL struct {
	Funder *funder.SQL
	Repos  *repo.Repositories
}

func (s SQL) FundAndSave(ctx context.Context, build Build) error {
	return s.Repos.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		action, err := build(func(args funder.FundArgs) (*funder.Result, error) {
			return s.Funder.FundWithConstraints(ctx, args, tx)
		})
		if err != nil {
			return err
		}
		return s.Repos.CreateTransactionInTx(ctx, tx, action)
	})
}
