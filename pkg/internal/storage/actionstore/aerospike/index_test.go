package aerospike

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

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
