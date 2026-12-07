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
	// resolveUnchanged also looks up the reference and labels when the event changes no
	// stored state; without it they are only set alongside a state change. On an error the
	// result may still report a known tx (with no state change), so its event is forwarded.
	ProcessExternalTxStatusUpdate(ctx context.Context, ev wdk.BroadcastStatusEvent, resolveUnchanged bool) (*wdk.ExternalTxStatusUpdateResult, error)

	// GetKeyValue / SetKeyValue expose the key_value table for small instance state
	// (e.g. the SSE replay cursor).
	GetKeyValue(ctx context.Context, key string) ([]byte, bool, error)
	SetKeyValue(ctx context.Context, key string, value []byte) error
}
