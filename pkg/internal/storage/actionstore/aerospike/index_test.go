package aerospike

import (
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/storage/funder"
)

func TestSweepShardSurvivesClaimsBetweenPages(t *testing.T) {
	coins := make([]funder.Candidate, 0, 2*sweepPageSize+1)
	for i := range 2*sweepPageSize + 1 {
		coins = append(coins, funder.Candidate{OutputID: uint(i + 1), Satoshis: uint64(1000 + i), EstimatedInputSize: 148})
	}
	original := slices.Clone(coins)
	calls := 0
	var got []funder.Candidate
	err := sweepPages(func(lower string) ([]funder.Candidate, error) {
		if calls == 1 {
			// Concurrent writers claim an early coin and the page boundary.
			coins = slices.Delete(coins, sweepPageSize-1, sweepPageSize)
			coins = slices.Delete(coins, 0, 1)
		}
		calls++
		start, _ := slices.BinarySearchFunc(coins, lower, func(c funder.Candidate, key string) int {
			return strings.Compare(position(c.Satoshis, c.OutputID), key)
		})
		return slices.Clone(coins[start:min(start+sweepPageSize, len(coins))]), nil
	}, func(c funder.Candidate) { got = append(got, c) })
	require.NoError(t, err)
	require.Equal(t, original, got)
	require.Equal(t, 3, calls)
}

func TestParseEntry(t *testing.T) {
	c, err := parseEntry(position(20000, 7), 148)
	require.NoError(t, err)
	require.Equal(t, uint64(20000), c.Satoshis)
	require.Equal(t, uint(7), c.OutputID)
	require.Equal(t, uint64(148), c.EstimatedInputSize)

	c, err = parseEntry(position(math.MaxInt64, 1), 148)
	require.NoError(t, err)
	require.Equal(t, uint64(math.MaxInt64), c.Satoshis)

	for name, tc := range map[string]struct {
		key  string
		size int
	}{
		"satoshis above int64": {position(math.MaxInt64+1, 1), 148},
		"short key":            {"00", 148},
		"not hex":              {"zzzzzzzzzzzzzzzz0000000000000001", 148},
		"zero size":            {position(1, 1), 0},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseEntry(tc.key, tc.size)
			require.Error(t, err)
		})
	}
}
