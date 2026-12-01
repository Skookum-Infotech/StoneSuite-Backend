package quickbooks

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUnscopedContextCoversEverything(t *testing.T) {
	s := scopeOf(context.Background())
	assert.False(t, s.active())
	assert.True(t, s.keeps("any"), "a full run keeps every record")
	assert.False(t, s.skipsPull(nil))
	assert.False(t, s.endsAfterPull(nil))
	assert.True(t, s.endsAfterPull(pullTarget{"1"}), "a webhook run still stops after the pull")
	assert.False(t, s.leavesCursor())
}

func TestScopedContextCoversOneRecord(t *testing.T) {
	s := scopeOf(withRecordScope(context.Background(), "u1"))
	assert.True(t, s.active())
	assert.True(t, s.keeps("u1"))
	assert.False(t, s.keeps("u2"))
	assert.True(t, s.leavesCursor(), "the next full run still owes the rest of the window")
	assert.True(t, s.skipsPull(nil), "a record that was never sent has nothing to look up")
	assert.False(t, s.skipsPull(pullTarget{"7"}))
	assert.False(t, s.endsAfterPull(pullTarget{"7"}), "a scoped run goes on to push its record")
}

func TestScopePullsOnlyTheLinkedCounterpart(t *testing.T) {
	maps := &mappingIndex{byLocal: map[string]Mapping{"u1": {LocalID: "u1", QBOID: "42"}}, byQBO: map[string]Mapping{}}
	assert.Equal(t, pullTarget{"42"}, recordScope{localID: "u1", set: true}.pull(maps))
	assert.Empty(t, recordScope{localID: "other", set: true}.pull(maps), "an unlinked record has no counterpart")
}

func TestRecordDepsRejectsAnUnknownEntity(t *testing.T) {
	_, err := recordDeps(context.Background(), nil, recordRef{Entity: "estimate", ID: "x"})
	assert.ErrorIs(t, err, ErrNotSyncableRecord)
}
