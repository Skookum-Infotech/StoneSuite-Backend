package proposedaction

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestCountSince_EmptyIdentity(t *testing.T) {
	s := &Store{}
	n, err := s.CountSince(context.Background(), nil, "", time.Now())
	assert.ErrorIs(t, err, ErrEmptyIdentity)
	assert.Zero(t, n)
}
