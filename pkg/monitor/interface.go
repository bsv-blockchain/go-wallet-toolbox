package monitor

import (
	"context"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// MonitoredStorage defines the minimum storage functionality used by the monitor.
type MonitoredStorage interface {
	// SynchronizeTransactionStatuses may return committed statuses together with a non-nil
	// error; those statuses must still be published.
	SynchronizeTransactionStatuses(ctx context.Context) ([]wdk.TxSynchronizedStatus, error)
	SendWaitingTransactions(ctx context.Context, minTransactionAge time.Duration) (*wdk.ProcessActionResult, error)
	AbortAbandoned(ctx context.Context) error
	UnFail(ctx context.Context) error

	HandleReorg(ctx context.Context, orphanedBlockHashes []string) error
	// ProcessNewTip only records the new tip; it does not poll or change any transaction.
	ProcessNewTip(ctx context.Context, height uint32, hash string) error

	// ProcessExternalTxStatusUpdate applies a broadcaster-pushed lifecycle update
	// (e.g. from the Arcade SSE stream). Known=false means the tx is not in this storage.
	ProcessExternalTxStatusUpdate(ctx context.Context, ev wdk.BroadcastStatusEvent) (*wdk.ExternalTxStatusUpdateResult, error)

	// GetKeyValue / SetKeyValue expose the key_value table for small instance state
	// (e.g. the SSE replay cursor).
	GetKeyValue(ctx context.Context, key string) ([]byte, bool, error)
	SetKeyValue(ctx context.Context, key string, value []byte) error
}
