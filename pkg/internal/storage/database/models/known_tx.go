package models

import (
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// idx_known_txes_status_created_at_tx_id serves check_for_proofs: it filters by status and
// pages in (created_at, tx_id) order, so without it every page sorts the whole backlog.
type KnownTx struct {
	CreatedAt time.Time `gorm:"index:idx_known_txes_status_created_at_tx_id,priority:2"`
	UpdatedAt time.Time

	TxID string `gorm:"type:varchar(64);primaryKey;index:idx_known_txes_status_created_at_tx_id,priority:3"`

	Status              wdk.ProvenTxReqStatus    `gorm:"default:unknown;index:idx_known_txes_status_created_at_tx_id,priority:1"`
	BroadcasterStatus   wdk.StandardizedTxStatus `gorm:"type:varchar(32);default:''"` // latest Arcade SSE status; local only, not synced
	Attempts            uint64
	RebroadcastAttempts uint64 `gorm:"column:rebroadcast_attempts;default:0"`
	Notified            bool
	Batch               *string `gorm:"index"`
	// Notify is an opaque JSON blob used by the TypeScript wallet to track
	// which transactions to notify when proofs arrive. Stored and returned
	// unchanged for sync round-trip compatibility.
	Notify string `gorm:"type:text;default:'{}'"`

	WasBroadcast bool
	// BroadcastAt is when this wallet first claimed the tx for a post. It is cleared when
	// the tx is requeued for a rebroadcast, so the proof wait starts again. NULL means the
	// wallet never posted it (e.g. internalized), so there is no proof push to wait for.
	BroadcastAt *time.Time

	RawTx     []byte
	InputBeef []byte

	BlockHeight *uint32
	MerklePath  []byte
	MerkleRoot  *string
	BlockHash   *string

	TxNotes []*TxNote `gorm:"foreignKey:TxID;references:TxID"`
}

// HasMerklePath returns true if the MerklePath field contains data, indicating the presence of a Merkle proof.
func (p *KnownTx) HasMerklePath() bool {
	return len(p.MerklePath) > 0
}
