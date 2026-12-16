package entity

import (
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/history"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type KnownTxForStatusSync struct {
	TxID                string
	Attempts            uint64
	RebroadcastAttempts uint64
	Status              wdk.ProvenTxReqStatus
	WasBroadcast        bool
	Batch               *string
	// CreatedAt is the tx's position in the status sync order (with TxID breaking ties).
	CreatedAt time.Time
}

// KnownTxSyncCursor is a position in the status sync order (created_at, then tx_id): a page
// read after it starts with the first tx past that position.
type KnownTxSyncCursor struct {
	CreatedAt time.Time `json:"createdAt"`
	TxID      string    `json:"txId"`
}

// CursorOf returns the position of the tx in the status sync order.
func (k *KnownTxForStatusSync) CursorOf() *KnownTxSyncCursor {
	return &KnownTxSyncCursor{CreatedAt: k.CreatedAt, TxID: k.TxID}
}

type KnownTxAsMined struct {
	TxID        string
	BlockHeight uint32
	MerklePath  []byte
	MerkleRoot  string
	BlockHash   string
	Notes       []history.Builder
}
