package meta

import (
	"strconv"
	"testing"

	"github.com/juicedata/juicefs/pkg/meta/hashring"
	"github.com/stretchr/testify/require"
)

func TestNodesFingerprintSameAsRustImplementation(t *testing.T) {
	t.Run("empty set", func(t *testing.T) {
		got := nodesFingerprintFromMap(t, map[string]uint32{})
		require.Equal(t, uint64(3244421341483603138), got)
	})

	t.Run("same members different order", func(t *testing.T) {
		nodesA := map[string]uint32{
			"node-c": hashring.DefaultVnodeCount,
			"node-a": hashring.DefaultVnodeCount,
			"node-b": hashring.DefaultVnodeCount,
		}
		nodesB := map[string]uint32{
			"node-b": hashring.DefaultVnodeCount,
			"node-c": hashring.DefaultVnodeCount,
			"node-a": hashring.DefaultVnodeCount,
		}

		expected := uint64(9892824035723257807)
		require.Equal(t, expected, nodesFingerprintFromMap(t, nodesA))
		require.Equal(t, expected, nodesFingerprintFromMap(t, nodesB))
	})
}

func nodesFingerprintFromMap(t *testing.T, nodes map[string]uint32) uint64 {
	t.Helper()

	got, err := strconv.ParseUint(nodesFingerprint(nodes), 10, 64)
	require.NoError(t, err)
	return got
}
