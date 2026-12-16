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

func TestOverwritableBroadcasterStatuses(t *testing.T) {
	t.Run("a status replaces nothing yet, itself and earlier statuses", func(t *testing.T) {
		got := wdk.TxUpdateStatusSeenOnNetwork.OverwritableBroadcasterStatuses()

		assert.Contains(t, got, wdk.StandardizedTxStatus(""))
		assert.Contains(t, got, wdk.TxUpdateStatusSeenOnNetwork)
		assert.Contains(t, got, wdk.TxUpdateStatusReceived)
		assert.NotContains(t, got, wdk.TxUpdateStatusSeenMultipleNodes)
		assert.NotContains(t, got, wdk.TxUpdateStatusMined)
	})

	t.Run("mined replaces a rejection, immutable replaces mined", func(t *testing.T) {
		assert.Contains(t, wdk.TxUpdateStatusMined.OverwritableBroadcasterStatuses(), wdk.TxUpdateStatusInvalidTx)
		assert.Contains(t, wdk.TxUpdateStatusImmutable.OverwritableBroadcasterStatuses(), wdk.TxUpdateStatusMined)
		assert.NotContains(t, wdk.TxUpdateStatusMined.OverwritableBroadcasterStatuses(), wdk.TxUpdateStatusImmutable)
	})

	t.Run("statuses that are not stored replace nothing", func(t *testing.T) {
		assert.Nil(t, wdk.TxUpdateStatusUnknown.OverwritableBroadcasterStatuses())
		assert.Nil(t, wdk.StandardizedTxStatus("").OverwritableBroadcasterStatuses())
		assert.Nil(t, wdk.TxUpdateStatusBroadcasted.OverwritableBroadcasterStatuses())
	})
}

func TestStandardizedTxStatusProvenTxReqStatuses(t *testing.T) {
	coarse := []wdk.StandardizedTxStatus{
		wdk.TxUpdateStatusWaiting,
		wdk.TxUpdateStatusBroadcasted,
		wdk.TxUpdateStatusMined,
		wdk.TxUpdateStatusInvalidTx,
		wdk.TxUpdateStatusDoubleSpend,
		wdk.TxUpdateStatusUnknown,
	}
	for _, status := range coarse {
		t.Run(string(status), func(t *testing.T) {
			got := status.ProvenTxReqStatuses()

			assert.NotEmpty(t, got)
			for _, provenStatus := range got {
				assert.Equal(t, status, provenStatus.ToStandardizedStatus())
			}
		})
	}

	assert.Equal(t, []wdk.ProvenTxReqStatus{wdk.ProvenTxStatusCompleted}, wdk.TxUpdateStatusMined.ProvenTxReqStatuses())
	assert.Empty(t, wdk.TxUpdateStatusAborted.ProvenTxReqStatuses())
}
