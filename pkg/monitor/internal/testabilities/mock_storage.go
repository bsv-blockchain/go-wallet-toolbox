package testabilities

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

// CannedSendWaitingTxID is the txID carried by the canned SendWaitingTransactions result below, so
// tests asserting the SendWaiting task's channel forwarding can match the emitted message.
const CannedSendWaitingTxID = "0000000000000000000000000000000000000000000000000000000000000abc"

// CannedSendWaitingResult is returned by MockStorage.SendWaitingTransactions. It carries a single
// NotDelayedResults entry so the SendWaiting monitor task has something to forward onto the
// TxBroadcasted channel (previously the storage layer always returned nil, so the forwarding path
// was dead code that no test could exercise).
var CannedSendWaitingResult = &wdk.ProcessActionResult{
	NotDelayedResults: []wdk.ReviewActionResult{
		{
			TxID:      primitives.TXIDHexString(CannedSendWaitingTxID),
			Status:    wdk.ReviewActionResultStatusSuccess,
			Reference: "canned-reference",
			Labels:    []string{"canned-label"},
		},
	},
}

type MockStorage struct {
	SynchronizeTransactionStatusesCalled atomic.Int64
	FailAbandonedCalled                  atomic.Int64

	SendWaitingTransactionsCalled    atomic.Int64
	SendWaitingLastMinTransactionAge time.Duration
	UnFailCalled                     atomic.Int64
	HandleReorgCalled                atomic.Int64
	ProcessNewTipCalled              atomic.Int64

	ProcessExternalTxStatusUpdateCalled atomic.Int64
	// ResolveUnchangedCalled counts ProcessExternalTxStatusUpdate calls with resolveUnchanged set.
	ResolveUnchangedCalled atomic.Int64
	GetKeyValueCalled      atomic.Int64
	SetKeyValueCalled      atomic.Int64

	// ExternalTxStatusResult, when set, decides what ProcessExternalTxStatusUpdate
	// returns for an event (nil result = tx unknown to storage).
	ExternalTxStatusResult func(ev wdk.BroadcastStatusEvent) *wdk.ExternalTxStatusUpdateResult

	mu             sync.Mutex
	keyValues      map[string][]byte
	externalEvents []wdk.BroadcastStatusEvent
}

func (m *MockStorage) SynchronizeTransactionStatuses(_ context.Context) ([]wdk.TxSynchronizedStatus, error) {
	m.SynchronizeTransactionStatusesCalled.Add(1)
	return nil, nil
}

func (m *MockStorage) SendWaitingTransactions(_ context.Context, minTransactionAge time.Duration) (*wdk.ProcessActionResult, error) {
	m.SendWaitingTransactionsCalled.Add(1)
	m.SendWaitingLastMinTransactionAge = minTransactionAge
	return CannedSendWaitingResult, nil
}

func (m *MockStorage) AbortAbandoned(_ context.Context) error {
	m.FailAbandonedCalled.Add(1)
	return nil
}

func (m *MockStorage) UnFail(_ context.Context) error {
	m.UnFailCalled.Add(1)
	return nil
}

func (m *MockStorage) HandleReorg(_ context.Context, _ []string) error {
	m.HandleReorgCalled.Add(1)
	return nil
}

func (m *MockStorage) ProcessNewTip(_ context.Context, _ uint32, _ string) error {
	m.ProcessNewTipCalled.Add(1)
	return nil
}

func (m *MockStorage) ProcessExternalTxStatusUpdate(_ context.Context, ev wdk.BroadcastStatusEvent, resolveUnchanged bool) (*wdk.ExternalTxStatusUpdateResult, error) {
	m.mu.Lock()
	m.externalEvents = append(m.externalEvents, ev)
	if resolveUnchanged {
		m.ResolveUnchangedCalled.Add(1)
	}

	// Bump the call counter last, under the lock, so a test that waits for the
	// counter to reach N is guaranteed to also observe N appended events. Events
	// apply concurrently through a bounded worker pool, so incrementing before the
	// append let the counter hit N while the Nth event was not yet recorded.
	m.ProcessExternalTxStatusUpdateCalled.Add(1)
	m.mu.Unlock()

	// Called without the lock, so a slow result (e.g. one that sleeps to stand in for a
	// DB write) does not serialize the concurrent applies.
	if m.ExternalTxStatusResult == nil {
		return nil, nil
	}
	return m.ExternalTxStatusResult(ev), nil
}

// ExternalEvents returns the external status events received so far (in order).
func (m *MockStorage) ExternalEvents() []wdk.BroadcastStatusEvent {
	m.mu.Lock()
	defer m.mu.Unlock()

	events := make([]wdk.BroadcastStatusEvent, len(m.externalEvents))
	copy(events, m.externalEvents)
	return events
}

func (m *MockStorage) GetKeyValue(_ context.Context, key string) ([]byte, bool, error) {
	m.GetKeyValueCalled.Add(1)

	m.mu.Lock()
	defer m.mu.Unlock()

	value, found := m.keyValues[key]
	if !found {
		return nil, false, nil
	}

	// return a copy so callers cannot mutate the stored value
	valueCopy := make([]byte, len(value))
	copy(valueCopy, value)
	return valueCopy, true, nil
}

func (m *MockStorage) SetKeyValue(_ context.Context, key string, value []byte) error {
	m.SetKeyValueCalled.Add(1)

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.keyValues == nil {
		m.keyValues = make(map[string][]byte)
	}
	m.keyValues[key] = value
	return nil
}
