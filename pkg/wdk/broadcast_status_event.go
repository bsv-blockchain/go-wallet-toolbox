package wdk

// BroadcastStatusEvent is a transaction lifecycle update pushed by the broadcaster
// (e.g. the Arcade SSE stream) rather than discovered by polling.
type BroadcastStatusEvent struct {
	// EventID is an opaque stream cursor (Arcade: nanosecond timestamp) used to resume the stream.
	EventID string
	TxID    string
	// Status is the broadcaster lifecycle status. Arcade (models.Status) values include:
	// RECEIVED | SENT_TO_NETWORK | ACCEPTED_BY_NETWORK | SEEN_ON_NETWORK |
	// SEEN_MULTIPLE_NODES | STUMP_PROCESSING | MINED | IMMUTABLE | REJECTED |
	// DOUBLE_SPEND_ATTEMPTED | PENDING_RETRY (and legacy SEEN_ON_MULTIPLE_NODES).
	Status      string
	BlockHash   string
	BlockHeight uint32
	// MerklePath is the hex-encoded BRC-74 BUMP for MINED/IMMUTABLE frames when
	// Arcade includes it on the SSE event; empty on pre-mined frames and when
	// catchup omits the path (client falls back to GET /tx or polling).
	MerklePath   string
	ExtraInfo    string
	CompetingTxs []string
}

// Broadcaster lifecycle statuses as sent by Arcade (models.Status / docs/sse.md).
// This is the single list of the raw strings; other packages refer to these.
const (
	BroadcasterStatusUnknown              = "UNKNOWN"
	BroadcasterStatusReceived             = "RECEIVED"
	BroadcasterStatusSentToNetwork        = "SENT_TO_NETWORK"
	BroadcasterStatusAcceptedByNetwork    = "ACCEPTED_BY_NETWORK"
	BroadcasterStatusSeenOnNetwork        = "SEEN_ON_NETWORK"
	BroadcasterStatusSeenMultipleNodes    = "SEEN_MULTIPLE_NODES"
	BroadcasterStatusSeenOnMultipleNodes  = "SEEN_ON_MULTIPLE_NODES" // legacy docs alias of SEEN_MULTIPLE_NODES
	BroadcasterStatusStumpProcessing      = "STUMP_PROCESSING"
	BroadcasterStatusMined                = "MINED"
	BroadcasterStatusImmutable            = "IMMUTABLE"
	BroadcasterStatusRejected             = "REJECTED"
	BroadcasterStatusDoubleSpendAttempted = "DOUBLE_SPEND_ATTEMPTED"
	BroadcasterStatusPendingRetry         = "PENDING_RETRY"
	// ARC-only intermediates that some hosts still emit; not Arcade statuses.
	BroadcasterStatusAnnouncedToNetwork = "ANNOUNCED_TO_NETWORK"
	BroadcasterStatusStored             = "STORED"
)

// StandardizedStatus maps the broadcaster lifecycle status to a StandardizedTxStatus.
// An unrecognized status maps to TxUpdateStatusUnknown.
func (e BroadcastStatusEvent) StandardizedStatus() StandardizedTxStatus {
	switch e.Status {
	case BroadcasterStatusReceived:
		return TxUpdateStatusReceived
	case BroadcasterStatusSentToNetwork:
		return TxUpdateStatusSentToNetwork
	case BroadcasterStatusAcceptedByNetwork:
		return TxUpdateStatusAcceptedByNetwork
	case BroadcasterStatusSeenOnNetwork:
		return TxUpdateStatusSeenOnNetwork
	case BroadcasterStatusSeenMultipleNodes, BroadcasterStatusSeenOnMultipleNodes:
		return TxUpdateStatusSeenMultipleNodes
	case BroadcasterStatusStumpProcessing:
		return TxUpdateStatusStumpProcessing
	case BroadcasterStatusMined:
		return TxUpdateStatusMined
	case BroadcasterStatusImmutable:
		return TxUpdateStatusImmutable
	case BroadcasterStatusRejected:
		return TxUpdateStatusInvalidTx
	case BroadcasterStatusDoubleSpendAttempted:
		return TxUpdateStatusDoubleSpend
	case BroadcasterStatusPendingRetry:
		return TxUpdateStatusPendingRetry
	default:
		return TxUpdateStatusUnknown
	}
}

// broadcasterStatusRank orders the stored broadcaster statuses along the lifecycle.
// A status not listed here is never stored.
var broadcasterStatusRank = map[StandardizedTxStatus]int{
	TxUpdateStatusReceived:          1,
	TxUpdateStatusPendingRetry:      1,
	TxUpdateStatusSentToNetwork:     2,
	TxUpdateStatusAcceptedByNetwork: 3,
	TxUpdateStatusSeenOnNetwork:     4,
	TxUpdateStatusSeenMultipleNodes: 5,
	TxUpdateStatusStumpProcessing:   6,
	TxUpdateStatusInvalidTx:         7,
	TxUpdateStatusDoubleSpend:       7,
	TxUpdateStatusMined:             8,
	TxUpdateStatusImmutable:         9,
}

// OverwritableBroadcasterStatuses returns the stored broadcaster statuses that s may
// replace: none yet (""), and every status of the same or a lower lifecycle rank, so a
// replayed older event never moves the stored status backwards. It returns nil when s
// is not a broadcaster status to store (e.g. TxUpdateStatusUnknown).
func (s StandardizedTxStatus) OverwritableBroadcasterStatuses() []StandardizedTxStatus {
	rank, ok := broadcasterStatusRank[s]
	if !ok {
		return nil
	}
	result := []StandardizedTxStatus{""}
	for status, r := range broadcasterStatusRank {
		if r <= rank {
			result = append(result, status)
		}
	}
	return result
}

// ExternalTxStatusUpdateResult is the outcome of applying a broadcaster-pushed
// lifecycle update to storage.
type ExternalTxStatusUpdateResult struct {
	// Known reports whether the transaction exists in this storage. Events for
	// unknown transactions are ignored and must not be forwarded.
	Known bool
	// Reference and Labels are set alongside a state change; for an event that changed
	// nothing only when the caller asked for them. They are empty if the lookup failed.
	Reference string
	Labels    []string
	// Synchronized holds the statuses of transactions whose stored state changed.
	Synchronized []TxSynchronizedStatus
}
