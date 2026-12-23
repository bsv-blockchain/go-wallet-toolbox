package defs

import "fmt"

const (
	scriptHashHistoryPageLimitMaximum = 5000
	defaultScriptHashHistoryPageLimit = 100
)

// Bitails configures the Bitails service
type Bitails struct {
	Enabled                    bool   `mapstructure:"enabled"`
	APIKey                     string `mapstructure:"api_key"`
	ScriptHashHistoryPageLimit int    `mapstructure:"script_hash_history_page_limit"`
	// DisableBroadcast keeps the service out of every broadcast path (the Arcade failover
	// chain and the broadcast queues); it is still used for lookups such as merkle proofs.
	DisableBroadcast bool `mapstructure:"disable_broadcast"`
}

// Validate checks if the Bitails configuration is valid
func (b *Bitails) Validate() error {
	if !b.Enabled {
		return nil
	}
	if b.ScriptHashHistoryPageLimit <= 0 {
		return fmt.Errorf("script hash history page limit must be greater than 0")
	}
	if b.ScriptHashHistoryPageLimit > scriptHashHistoryPageLimitMaximum {
		return fmt.Errorf("script hash history page limit must not exceed %d", scriptHashHistoryPageLimitMaximum)
	}
	return nil
}
