// Package actionstore defines the atomic write used when creating a wallet action.
package actionstore

import (
	"context"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/funder"
)

// Fund applies the wallet policy using the current write attempt.
type Fund func(funder.FundArgs) (*funder.Result, error)

// Build may try another basket. It must finish before the write attempt closes.
// It must not publish results or perform external I/O.
type Build func(Fund) (*entity.NewTx, error)

// Writer commits the built action and all its claims together. A backend must
// resolve an uncertain commit before reporting a retryable contention error.
type Writer interface {
	FundAndSave(context.Context, Build) error
}
