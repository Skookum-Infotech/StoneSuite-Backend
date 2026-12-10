package controllers

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSplitCSV(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"create", []string{"create"}},
		{" create, convert ,", []string{"create", "convert"}},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, splitCSV(tc.in), tc.in)
	}
}
