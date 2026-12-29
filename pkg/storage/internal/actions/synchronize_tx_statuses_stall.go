package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/entity"
)

const (
	// syncMaxStalledRuns is how many runs in a row may cut off the lookup of the same first
	// candidate before that lookup counts as a failed attempt. A cut-off lookup is normally not
	// an attempt and the next run starts with it again; when it is the first candidate every
	// time (a provider slower than the run's budget), the pass would never move and the tx would
	// never be requeued.
	syncMaxStalledRuns  = 3
	stalledCandidateKey = "synchronize_tx_statuses_stalled_candidate"
)

// stalledCandidate is the first candidate whose lookup the last runs cut off, and in how many
// runs in a row.
type stalledCandidate struct {
	TxID string `json:"txId"`
	Runs int    `json:"runs"`
}

// stallBefore returns the txID whose cut-off lookup this run counts as a failed attempt: the
// first candidate, when the runs before already cut it off syncMaxStalledRuns-1 times in a row.
func stallBefore(stalled *stalledCandidate, txsToSync []*entity.KnownTxForStatusSync) (giveUpOn string) {
	if stalled == nil || len(txsToSync) == 0 || txsToSync[0].TxID != stalled.TxID {
		return ""
	}
	if stalled.Runs+1 < syncMaxStalledRuns {
		return ""
	}
	return stalled.TxID
}

// stallAfter returns the stalled state after a run: one more run when the run stopped at its
// first candidate again, nil when it got past it.
func stallAfter(stalled *stalledCandidate, txsToSync []*entity.KnownTxForStatusSync, firstUnstarted string) *stalledCandidate {
	if firstUnstarted == "" || len(txsToSync) == 0 || txsToSync[0].TxID != firstUnstarted {
		return nil
	}
	if stalled != nil && stalled.TxID == firstUnstarted {
		return &stalledCandidate{TxID: firstUnstarted, Runs: stalled.Runs + 1}
	}
	return &stalledCandidate{TxID: firstUnstarted, Runs: 1}
}

// getStalledCandidate reads the stalled state; a failed read only means no stall is known.
func (s *synchronizeTxStatuses) getStalledCandidate(ctx context.Context) *stalledCandidate {
	obj, ok, err := s.keyValueRepo.Get(ctx, stalledCandidateKey)
	if err != nil {
		s.logger.WarnContext(ctx, "failed to read the stalled proof candidate", slog.Any("err", err))
		return nil
	}
	if !ok {
		return nil
	}

	var stalled *stalledCandidate
	if err := json.Unmarshal(obj, &stalled); err != nil {
		s.logger.WarnContext(ctx, "failed to parse the stalled proof candidate", slog.Any("err", err))
		return nil
	}
	return stalled
}

// recordStall stores the stalled state when it changed. A failed write is logged only: at worst
// the next run starts the count over.
func (s *synchronizeTxStatuses) recordStall(ctx context.Context, before, after *stalledCandidate) {
	if before == nil && after == nil {
		return
	}
	if err := s.setStalledCandidate(ctx, after); err != nil {
		s.logger.WarnContext(ctx, "failed to store the stalled proof candidate", slog.Any("err", err))
	}
	if after != nil {
		s.logger.InfoContext(ctx, "the proof lookup of the run's first candidate was cut off",
			slog.String("txID", after.TxID), slog.Int("runsInARow", after.Runs), slog.Int("limit", syncMaxStalledRuns))
	}
}

func (s *synchronizeTxStatuses) setStalledCandidate(ctx context.Context, stalled *stalledCandidate) error {
	data, err := json.Marshal(stalled)
	if err != nil {
		return fmt.Errorf("failed to marshal stalled proof candidate: %w", err)
	}
	if err := s.keyValueRepo.Set(ctx, stalledCandidateKey, data); err != nil {
		return fmt.Errorf("failed to set stalled proof candidate: %w", err)
	}
	return nil
}
