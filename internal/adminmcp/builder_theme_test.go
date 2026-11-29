package adminmcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestThemeScalesMatchTheStorefront(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(
		"..", "..", "testdata", "fixtures", "storefront", "theme-scale-cases.json"))
	require.NoError(t, err)
	var cases []struct {
		Source string            `json:"source"`
		Scale  map[string]string `json:"scale"`
	}
	require.NoError(t, json.Unmarshal(raw, &cases))
	require.NotEmpty(t, cases)

	for _, tc := range cases {
		assert.Equal(t, tc.Scale, themeScaleFrom(tc.Source), tc.Source)
	}
}

func TestListBlocksFollowsPlacement(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(
		"..", "..", "testdata", "fixtures", "storefront", "placement-cases.json"))
	require.NoError(t, err)
	var cases []struct {
		Groups    []string `json:"groups"`
		Templates []string `json:"templates"`
		Document  string   `json:"document"`
		Allowed   bool     `json:"allowed"`
	}
	require.NoError(t, json.Unmarshal(raw, &cases))
	require.NotEmpty(t, cases)

	for _, tc := range cases {
		got := placementAllowed(tc.Groups, tc.Templates, tc.Document)
		assert.Equal(t, tc.Allowed, got,
			"groups=%#v templates=%#v doc=%s", tc.Groups, tc.Templates, tc.Document)
	}
}
