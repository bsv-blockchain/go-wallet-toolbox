package wdk

import (
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

// ListTransactionsArgs defines arguments for listing transactions with their status updates
type ListTransactionsArgs struct {
	// Limit is the maximum number of transactions to return
	Limit primitives.PositiveIntegerDefault10Max10000 `json:"limit,omitempty"`
	// Offset is the number of transactions to skip before returning results
	Offset primitives.PositiveInteger `json:"offset,omitempty"`
	// Status filters transactions by their update status
	Status *StandardizedTxStatus `json:"status,omitempty"`
	// BroadcasterStatus filters transactions by the latest status reported by the
	// broadcaster (see CurrentTxStatus.BroadcasterStatus), independently of Status
	BroadcasterStatus *StandardizedTxStatus `json:"broadcasterStatus,omitempty"`
	// TxIDs filters transactions by any of the specified transaction IDs
	TxIDs []string `json:"txids,omitempty"`
	// Labels filters transactions by their labels
	Labels []string `json:"labels"`
	// LabelQueryMode defines how multiple labels are combined in the query (ALL or ANY)
	LabelQueryMode defs.QueryMode `json:"labelQueryMode"`
}

// ListTransactionsResult defines the result of listing transactions
type ListTransactionsResult struct {
	// TotalTransactions is the total number of transactions matching the query
	TotalTransactions primitives.PositiveInteger `json:"totalTransactions"`
	// Transactions is the list of transaction status updates
	Transactions []CurrentTxStatus `json:"transactions"`
}
