package circuitbreaker_test

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services/internal/circuitbreaker"
)

func TestStateChangeLogLevels(t *testing.T) {
	// given:
	var logs bytes.Buffer
	cb := circuitbreaker.New(slog.New(slog.NewTextHandler(&logs, nil)), circuitbreaker.Config{FailureThreshold: 1})

	// when: the circuit opens
	cb.RecordFailure(t.Context())

	// then: opening is a warning
	assert.Contains(t, logs.String(), `level=WARN msg="circuit breaker state change" service=circuit-breaker from=closed to=open`)

	// when: it closes again
	logs.Reset()
	cb.RecordSuccess(t.Context())

	// then: recovery stays at info
	assert.Contains(t, logs.String(), `level=INFO msg="circuit breaker state change"`)
}
