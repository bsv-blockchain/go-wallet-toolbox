package actions

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/history"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/logging"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// extStatusKnownTxRepo reports one stored status and lets every advance apply.
type extStatusKnownTxRepo struct {
	KnownTxRepo // embed interface; unimplemented methods panic if unexpectedly called

	status         wdk.ProvenTxReqStatus
	broadcasterErr error
	advanced       bool
}

func (r *extStatusKnownTxRepo) FindKnownTxStatuses(_ context.Context, txIDs ...string) (map[string]wdk.ProvenTxReqStatus, error) {
	return map[string]wdk.ProvenTxReqStatus{txIDs[0]: r.status}, nil
}

func (r *extStatusKnownTxRepo) UpdateBroadcasterStatus(context.Context, string, wdk.StandardizedTxStatus) error {
	return r.broadcasterErr
}

func (r *extStatusKnownTxRepo) AdvanceKnownTxToBroadcasted(_ context.Context, _ string, _ []wdk.ProvenTxReqStatus, _ []history.Builder, _ bool) (bool, error) {
	r.advanced = true
	return true, nil
}

// extStatusTxRepo serves the reference and labels lookups, failing the ones it is told to.
type extStatusTxRepo struct {
	TransactionsRepo // embed interface; unimplemented methods panic if unexpectedly called

	refErr    error
	labelsErr error
}

func (r extStatusTxRepo) FindReferencesByTxIDs(_ context.Context, txIDs []string) (map[string]string, error) {
	if r.refErr != nil {
		return nil, r.refErr
	}
	return map[string]string{txIDs[0]: "ref"}, nil
}

func (r extStatusTxRepo) GetLabelsForTxIDs(_ context.Context, txIDs []string) (map[string][]string, error) {
	if r.labelsErr != nil {
		return nil, r.labelsErr
	}
	return map[string][]string{txIDs[0]: {"label"}}, nil
}

// The reference and labels only decorate a published status, so a failed lookup must
// neither fail the call nor hide a change that is already applied: the status would then
// be published by neither the stream nor the POST path, whose late result is skipped.
func TestProcessExternalTxStatusUpdateLookupFailureIsBestEffort(t *testing.T) {
	const txID = "deadbeef"
	lookupErr := errors.New("injected lookup error")

	tests := []struct {
		name             string
		storedStatus     wdk.ProvenTxReqStatus
		externalStatus   string
		refErr           error
		labelsErr        error
		wantSynchronized []wdk.ProvenTxReqStatus
		wantReference    string
	}{
		{
			name:             "applied change, reference lookup fails",
			storedStatus:     wdk.ProvenTxStatusSending,
			externalStatus:   "SEEN_ON_NETWORK",
			refErr:           lookupErr,
			wantSynchronized: []wdk.ProvenTxReqStatus{wdk.ProvenTxStatusUnmined},
		},
		{
			name:             "applied change, labels lookup fails",
			storedStatus:     wdk.ProvenTxStatusSending,
			externalStatus:   "SEEN_ON_NETWORK",
			labelsErr:        lookupErr,
			wantSynchronized: []wdk.ProvenTxReqStatus{wdk.ProvenTxStatusUnmined},
			wantReference:    "ref",
		},
		{
			name:           "unchanged event, reference lookup fails",
			storedStatus:   wdk.ProvenTxStatusUnmined,
			externalStatus: "RECEIVED",
			refErr:         lookupErr,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &process{
				logger:      logging.NewTestLogger(t),
				knownTxRepo: &extStatusKnownTxRepo{status: tc.storedStatus},
				txRepo:      extStatusTxRepo{refErr: tc.refErr, labelsErr: tc.labelsErr},
			}

			result, err := p.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
				TxID:   txID,
				Status: tc.externalStatus,
			}, true)

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.True(t, result.Known)

			var synchronized []wdk.ProvenTxReqStatus
			for _, res := range result.Synchronized {
				synchronized = append(synchronized, res.Status)
				assert.Equal(t, tc.wantReference, res.Reference)
				assert.Empty(t, res.Labels)
			}
			assert.Equal(t, tc.wantSynchronized, synchronized)
			assert.Equal(t, tc.wantReference, result.Reference)
			assert.Empty(t, result.Labels)
		})
	}
}

// The broadcaster status only informs ListTransactions, so failing to store it must not
// keep the event from being applied: the monitor moves the stream cursor past it.
func TestProcessExternalTxStatusUpdateBroadcasterStatusFailureIsBestEffort(t *testing.T) {
	// given:
	knownTxRepo := &extStatusKnownTxRepo{
		status:         wdk.ProvenTxStatusSending,
		broadcasterErr: errors.New("injected broadcaster status error"),
	}
	p := &process{
		logger:      logging.NewTestLogger(t),
		knownTxRepo: knownTxRepo,
		txRepo:      extStatusTxRepo{},
	}

	// when:
	result, err := p.ProcessExternalTxStatusUpdate(t.Context(), wdk.BroadcastStatusEvent{
		TxID:   "deadbeef",
		Status: wdk.BroadcasterStatusSeenOnNetwork,
	}, true)

	// then:
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Known)
	assert.True(t, knownTxRepo.advanced)
	require.Len(t, result.Synchronized, 1)
	assert.Equal(t, wdk.ProvenTxStatusUnmined, result.Synchronized[0].Status)
	assert.Equal(t, "ref", result.Reference)
}
