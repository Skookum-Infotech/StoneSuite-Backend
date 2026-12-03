package airouter

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Skookum-Infotech/go-rag/rag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMessages(t *testing.T) {
	tests := []struct {
		name  string
		prior []string
		want  []string
	}{
		{"no history", nil, []string{"q"}},
		{"one prior", []string{"a"}, []string{"a", "q"}},
		{"two prior", []string{"a", "b"}, []string{"a", "b", "q"}},
		{"keeps only the last two", []string{"a", "b", "c", "d"}, []string{"c", "d", "q"}},
		{"blank turns skipped", []string{"a", "  ", "b"}, []string{"a", "b", "q"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Messages("q", tc.prior)
			var contents []string
			for _, m := range got {
				assert.Equal(t, "user", m.Role, "router input must be user messages only")
				contents = append(contents, m.Content)
			}
			assert.Equal(t, tc.want, contents)
		})
	}
}

func TestMessagesDoNotIncludeSystemPrompt(t *testing.T) {
	sys, err := SystemPrompt(refToday)
	require.NoError(t, err)
	for _, m := range Messages("how many invoices?", []string{"hi"}) {
		assert.NotEqual(t, sys, m.Content)
	}
	assert.Equal(t, rag.Message{Role: "user", Content: "how many invoices?"}, Messages("how many invoices?", nil)[0])
}

// TestPackageImportsAreIsolated asserts the package imports only stdlib and go-rag.
func TestPackageImportsAreIsolated(t *testing.T) {
	const ragPrefix = "github.com/Skookum-Infotech/go-rag/"
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		require.NoError(t, err)
		for _, imp := range af.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			require.NoError(t, err)
			first, _, _ := strings.Cut(path, "/")
			isStd := !strings.Contains(first, ".")
			assert.True(t, isStd || strings.HasPrefix(path, ragPrefix), "%s imports %s", f, path)
		}
	}
}
