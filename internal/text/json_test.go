package text

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJSONSpellsATextAsItIs(t *testing.T) {
	got, err := JSON(map[string]string{"url": "https://a.test/?b=1&c=<2>"})

	require.NoError(t, err)
	assert.Equal(t, `{"url":"https://a.test/?b=1&c=<2>"}`, string(got))

	_, err = JSON(func() {})
	assert.Error(t, err)
}
