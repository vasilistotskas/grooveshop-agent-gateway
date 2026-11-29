package text

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLanguageName(t *testing.T) {
	assert.Equal(t, "Greek", LanguageName("el"))
	assert.Equal(t, "German", LanguageName("de"))
	assert.Equal(t, "!!", LanguageName("!!"))
}

func TestBaseLanguage(t *testing.T) {
	assert.Equal(t, "el", BaseLanguage("el-GR"))
	assert.Equal(t, "el", BaseLanguage("EL_gr"))
	assert.Equal(t, "en", BaseLanguage("en"))
}
