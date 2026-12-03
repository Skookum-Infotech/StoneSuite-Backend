//go:build dbtest

package proposedaction

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCountSince_PerIdentity(t *testing.T) {
	a := newFx(t)
	b := newFx(t)
	a.propose()
	a.propose()
	b.propose()

	since := time.Now().Add(-time.Hour)
	n, err := a.store.CountSince(a.ctx, a.pool, a.caller.IdentityID, since)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	n, err = a.store.CountSince(a.ctx, a.pool, b.caller.IdentityID, since)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	n, err = a.store.CountSince(a.ctx, a.pool, a.caller.IdentityID, time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.Zero(t, n)
}
