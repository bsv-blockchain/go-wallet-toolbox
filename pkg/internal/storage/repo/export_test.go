package repo

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/genquery"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
)

// NewUnspentChangeOutputsFinderForTest exposes the change-output lookup of SpendTransaction to
// the external test package. The query builder is created once, outside the returned function.
func NewUnspentChangeOutputsFinderForTest(tx *gorm.DB) func(userID int, transactionID uint) ([]*models.Output, error) {
	query := genquery.Use(tx)
	return func(userID int, transactionID uint) ([]*models.Output, error) {
		return findUnspentChangeOutputs(tx, query, userID, transactionID)
	}
}

// NewSpendableChangeOutputsFinderForTest exposes the change-output lookup of
// createUTXOsForSpendableOutputsByTxID to the external test package. The returned function
// reports how many outputs were found.
func NewSpendableChangeOutputsFinderForTest(tx *gorm.DB) func(ctx context.Context, txID string) (int, error) {
	query := genquery.Use(tx)
	return func(ctx context.Context, txID string) (int, error) {
		outputs, err := findSpendableChangeOutputsByTxID(ctx, query, txID)
		return len(outputs), err
	}
}

// Test-only handles on the unexported implementations, so external tests and benchmarks can run
// both implementations of the same operation against the same database.
var (
	UpsertKnownTxSingleStatement = upsertKnownTxSingleStatement
	UpsertKnownTxReadModifyWrite = upsertKnownTxReadModifyWrite
)

// SetBasketClockForTest replaces the clock of the basket registry behind txs.
func SetBasketClockForTest(txs *Transactions, now func() time.Time) {
	txs.baskets.now = now
}

// BasketRegistrySizeForTest reports how many baskets the registry behind txs holds.
func BasketRegistrySizeForTest(txs *Transactions) int {
	txs.baskets.mu.RLock()
	defer txs.baskets.mu.RUnlock()
	return len(txs.baskets.entries)
}
