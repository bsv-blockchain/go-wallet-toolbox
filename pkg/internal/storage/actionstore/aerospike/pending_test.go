package aerospike

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPendingShardSurvivesAcknowledgementsBetweenPages(t *testing.T) {
	entries := make([]string, 0, 257)
	for i := range 257 {
		entries = append(entries, fmt.Sprintf("%064x", i))
	}
	original := slices.Clone(entries)
	calls := 0
	got, err := appendPendingPages(nil, func(lower string) ([]any, error) {
		if calls == 1 {
			// Other workers acknowledge both an early item and the page boundary.
			entries = slices.Delete(entries, 127, 128)
			entries = slices.Delete(entries, 0, 1)
		}
		calls++
		start, _ := slices.BinarySearch(entries, lower)
		var page []any
		for _, id := range entries[start:min(start+pendingPageSize, len(entries))] {
			page = append(page, id)
		}
		return page, nil
	})
	require.NoError(t, err)
	require.Equal(t, original, got)
	require.Equal(t, 3, calls)
}
