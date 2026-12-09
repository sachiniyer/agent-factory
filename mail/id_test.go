package mail

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewIDFormat(t *testing.T) {
	id, err := newID(time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Len(t, id, 26)
	for _, c := range id {
		assert.True(t, strings.ContainsRune(ulidAlphabet, c), "id %q contains %c outside the Crockford alphabet", id, c)
	}
	// The top group holds only 2 bits, so the first char is '0'..'7'.
	assert.True(t, id[0] <= '7', "first char %c must satisfy the ULID overflow bound", id[0])
}

func TestNewIDSortableByTime(t *testing.T) {
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	prev, err := newID(base)
	require.NoError(t, err)
	for i := 1; i < 200; i++ {
		id, err := newID(base.Add(time.Duration(i) * time.Millisecond))
		require.NoError(t, err)
		assert.Greater(t, id, prev, "lexical order must be time order at %dms", i)
		prev = id
	}
}

func TestNewIDUniqueWithinMillisecond(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id, err := newID(now)
		require.NoError(t, err)
		assert.False(t, seen[id], "duplicate id %s", id)
		seen[id] = true
	}
}
