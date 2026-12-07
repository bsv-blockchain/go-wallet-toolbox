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

// StandardizedStatus maps the broadcaster lifecycle status to a StandardizedTxStatus.
// An unrecognized status maps to TxUpdateStatusUnknown.
func (e BroadcastStatusEvent) StandardizedStatus() StandardizedTxStatus {
	switch e.Status {
	case "RECEIVED":
		return TxUpdateStatusReceived
	case "SENT_TO_NETWORK":
		return TxUpdateStatusSentToNetwork
	case "ACCEPTED_BY_NETWORK":
		return TxUpdateStatusAcceptedByNetwork
	case "SEEN_ON_NETWORK":
		return TxUpdateStatusSeenOnNetwork
	case "SEEN_MULTIPLE_NODES", "SEEN_ON_MULTIPLE_NODES":
		return TxUpdateStatusSeenMultipleNodes
	case "STUMP_PROCESSING":
		return TxUpdateStatusStumpProcessing
	case "MINED":
		return TxUpdateStatusMined
	case "IMMUTABLE":
		return TxUpdateStatusImmutable
	case "REJECTED":
		return TxUpdateStatusInvalidTx
	case "DOUBLE_SPEND_ATTEMPTED":
		return TxUpdateStatusDoubleSpend
	case "PENDING_RETRY":
		return TxUpdateStatusPendingRetry
	default:
		return TxUpdateStatusUnknown
	}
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
