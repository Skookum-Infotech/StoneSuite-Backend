package auditstore

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEscapeLike(t *testing.T) {
	assert.Equal(t, `QT\_1\%\`, escapeLike(`QT_1%\`))
}

func TestNumberSQL_CoversEachResource(t *testing.T) {
	sql := numberSQL("a")
	for _, k := range numberKeys {
		assert.Contains(t, sql, "WHEN '"+k.resource+"'")
		assert.Contains(t, sql, "'"+k.key+"'")
	}
}
