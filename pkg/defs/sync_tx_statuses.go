package defs

// SynchronizeTxStatuses defines configuration for synchronizing transaction statuses with retry attempts.
// MaxAttempts specifies the maximum number of retry attempts allowed when synchronizing transaction statuses.
// If MaxAttempts is set to 0, it indicates that the synchronization will be attempted indefinitely.
// MaxRebroadcastAttempts specifies the maximum number of full rebroadcast cycles before a transaction is
// marked as invalid. If 0 (default), rebroadcasting continues indefinitely — the safe, recommended setting
// for most deployments. Set a positive value only when operators need a hard circuit breaker.
type SynchronizeTxStatuses struct {
	MaxAttempts            uint64 `mapstructure:"max_attempts"`
	MaxRebroadcastAttempts uint64 `mapstructure:"max_rebroadcast_attempts"`
	CheckNoSendPeriodHours uint64 `mapstructure:"check_no_send_period_hours"`
	BlocksDelay            uint   `mapstructure:"blocks_delay"`
	// ProofCheckAfterBlocks is how many blocks must be seen after a broadcast before
	// check_for_proofs polls the tx's merkle path itself, giving Arcade time to push the
	// proof over SSE first. 0 polls on every run. It applies only when Arcade SSE is
	// available; without it every unproven tx is polled on every run, as before.
	ProofCheckAfterBlocks uint `mapstructure:"proof_check_after_blocks"`
	// MaxTxsPerRun caps how many txs one check_for_proofs run checks, oldest first. A run has
	// about one task interval to finish, and checks each tx against the network: a larger
	// backlog is worked off over the following runs instead of overrunning the budget. 0 uses
	// DefaultMaxTxsPerRun.
	MaxTxsPerRun uint `mapstructure:"max_txs_per_run"`
}

// DefaultMaxTxsPerRun is the per-run cap of check_for_proofs when MaxTxsPerRun is not set. It
// fits the default 1-minute task interval against a remote Arcade with room to spare.
const DefaultMaxTxsPerRun uint = 1000

// EffectiveMaxTxsPerRun returns MaxTxsPerRun, or DefaultMaxTxsPerRun when it is not set.
func (s SynchronizeTxStatuses) EffectiveMaxTxsPerRun() uint {
	if s.MaxTxsPerRun == 0 {
		return DefaultMaxTxsPerRun
	}
	return s.MaxTxsPerRun
}

// EffectiveProofCheckAfterBlocks returns ProofCheckAfterBlocks when proofs arrive over SSE,
// and 0 (poll on every run) otherwise: without SSE, polling is the only source of proofs.
func (s SynchronizeTxStatuses) EffectiveProofCheckAfterBlocks(sseProofs bool) uint {
	if !sseProofs {
		return 0
	}
	return s.ProofCheckAfterBlocks
}

// DefaultSynchronizeTxStatuses returns the default configuration for synchronizing transaction statuses with retries.
func DefaultSynchronizeTxStatuses() SynchronizeTxStatuses {
	return SynchronizeTxStatuses{
		MaxAttempts:            100,
		MaxRebroadcastAttempts: 0,
		CheckNoSendPeriodHours: 24,
		BlocksDelay:            1,
		ProofCheckAfterBlocks:  2,
		MaxTxsPerRun:           DefaultMaxTxsPerRun,
	}
}
