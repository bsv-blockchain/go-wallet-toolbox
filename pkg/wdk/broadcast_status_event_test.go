package wdk_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestBroadcastStatusEventStandardizedStatus(t *testing.T) {
	tests := map[string]wdk.StandardizedTxStatus{
		"RECEIVED":               wdk.TxUpdateStatusReceived,
		"SENT_TO_NETWORK":        wdk.TxUpdateStatusSentToNetwork,
		"ACCEPTED_BY_NETWORK":    wdk.TxUpdateStatusAcceptedByNetwork,
		"SEEN_ON_NETWORK":        wdk.TxUpdateStatusSeenOnNetwork,
		"SEEN_MULTIPLE_NODES":    wdk.TxUpdateStatusSeenMultipleNodes,
		"SEEN_ON_MULTIPLE_NODES": wdk.TxUpdateStatusSeenMultipleNodes,
		"STUMP_PROCESSING":       wdk.TxUpdateStatusStumpProcessing,
		"MINED":                  wdk.TxUpdateStatusMined,
		"IMMUTABLE":              wdk.TxUpdateStatusImmutable,
		"REJECTED":               wdk.TxUpdateStatusInvalidTx,
		"DOUBLE_SPEND_ATTEMPTED": wdk.TxUpdateStatusDoubleSpend,
		"PENDING_RETRY":          wdk.TxUpdateStatusPendingRetry,
		"UNKNOWN":                wdk.TxUpdateStatusUnknown,
		"SOMETHING_NEW":          wdk.TxUpdateStatusUnknown,
	}
	for status, want := range tests {
		t.Run(status, func(t *testing.T) {
			assert.Equal(t, want, wdk.BroadcastStatusEvent{Status: status}.StandardizedStatus())
		})
	}
}
