package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// TestFirstAutoOpenCandidate pins the cold-start auto-open choice: the first
// instance in store order, else nil. A session titled "root" is ordinary now
// (#8247) — the picker does not prefer it.
func TestFirstAutoOpenCandidate(t *testing.T) {
	mk := func(title string) *session.Instance {
		restore := session.SetBackendFactoryForTest(func(_ session.InstanceOptions, _ string) (session.Backend, error) {
			return session.NewFakeBackend(), nil
		})
		defer restore()
		inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: t.TempDir(), Program: "claude"})
		require.NoError(t, err)
		return inst
	}

	t.Run("empty list returns nil", func(t *testing.T) {
		assert.Nil(t, firstAutoOpenCandidate(nil))
		assert.Nil(t, firstAutoOpenCandidate([]*session.Instance{}))
	})

	t.Run("sole session returns it", func(t *testing.T) {
		solo := mk("feature-x")
		assert.Same(t, solo, firstAutoOpenCandidate([]*session.Instance{solo}))
	})

	t.Run("first in store order wins", func(t *testing.T) {
		a := mk("feature-x")
		b := mk("feature-y")
		assert.Same(t, a, firstAutoOpenCandidate([]*session.Instance{a, b}))
	})

	t.Run("a session titled root is not preferred", func(t *testing.T) {
		work := mk("feature-x")
		root := mk("root")
		other := mk("feature-y")
		assert.Same(t, work, firstAutoOpenCandidate([]*session.Instance{work, other, root}))
		assert.Same(t, root, firstAutoOpenCandidate([]*session.Instance{root, work, other}))
	})
}
