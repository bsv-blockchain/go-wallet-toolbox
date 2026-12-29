package repo_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/database/models"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities/dbfixtures"
)

// The funder hot path filters UserUTXO rows by basket_name (and reserved_by_id)
// when selecting spendable UTXOs. A gorm tag typo ("not null,index" — a comma
// instead of a semicolon) meant GORM treated the whole string as a single
// unrecognized directive, so AutoMigrate created neither the NOT NULL
// constraint nor the index the hot path depends on (W1-5).

func TestMigrationCreatesUserUTXOBasketNameIndex(t *testing.T) {
	// given:
	db, cleanup := dbfixtures.TestDatabase(t) // Migrate already ran inside
	defer cleanup()

	migrator := db.DB.Migrator()

	// then: index exists
	require.True(t, migrator.HasIndex(&models.UserUTXO{}, "BasketName"),
		"basket_name index missing — funder hot path filters unindexed")

	// and: column is NOT NULL
	columns, err := migrator.ColumnTypes(&models.UserUTXO{})
	require.NoError(t, err)
	for _, c := range columns {
		if c.Name() == "basket_name" {
			nullable, ok := c.Nullable()
			require.True(t, ok)
			require.False(t, nullable, "basket_name must be NOT NULL")
			return
		}
	}
	t.Fatal("basket_name column not found")
}

// check_for_proofs pages through the txs due for a proof check with a status filter and a
// keyset in (created_at, tx_id) order. Without an index covering all three, each page sorts the
// whole matching backlog, which grows with exactly the backlog the poll is there to drain.

func TestMigrationCreatesKnownTxStatusSyncIndex(t *testing.T) {
	// given:
	db, cleanup := dbfixtures.TestDatabase(t) // Migrate already ran inside
	defer cleanup()

	// then:
	require.True(t, db.DB.Migrator().HasIndex(&models.KnownTx{}, "idx_known_txes_status_created_at_tx_id"),
		"(status, created_at, tx_id) index missing — check_for_proofs sorts the whole backlog on every page")

	// and: its columns are in the order the query needs. The definition is read from the database,
	// since the Postgres migrator's GetIndexes does not keep the column order.
	query := "SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?"
	if db.DB.Name() == "postgres" {
		query = "SELECT indexdef FROM pg_indexes WHERE schemaname = current_schema() AND indexname = ?"
	}
	var definition string
	require.NoError(t, db.DB.Raw(query, "idx_known_txes_status_created_at_tx_id").Scan(&definition).Error)
	require.Contains(t, strings.NewReplacer("`", "", `"`, "", " ", "").Replace(definition), "(status,created_at,tx_id)")
}
