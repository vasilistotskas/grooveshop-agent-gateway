package builderassistant

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
)

func referenceConfig(images, imageBytes, htmlBytes, ordinary int) config.Config {
	return config.Config{
		BuilderReferenceMaxImages:     images,
		BuilderReferenceMaxImageBytes: imageBytes,
		BuilderReferenceMaxHTMLBytes:  htmlBytes,
		BuilderAssistantMaxBodyBytes:  ordinary,
	}
}

// maximalPlanRequest is the largest request a configuration lets in: every
// image at its byte cap, the HTML at its cap and as long as JSON can write
// it, the flag at the value JSON writes longest (false), and the request's
// own texts filling the room the ordinary cap gives them.
func maximalPlanRequest(t *testing.T, cfg config.Config) []byte {
	t.Helper()
	const key, locale = "page:about", "en"
	images := make([]referenceImage, cfg.BuilderReferenceMaxImages)
	for i := range images {
		images[i] = referenceImage{MediaType: "image/jpeg",
			Data: strings.Repeat("A", base64.StdEncoding.EncodedLen(cfg.BuilderReferenceMaxImageBytes))}
	}
	raw, err := json.Marshal(assistantRequest{
		DocumentKey: key, Mode: modePlan, Locale: locale,
		Message: strings.Repeat("a", cfg.BuilderAssistantMaxBodyBytes-len(key)-len(locale)),
		References: &references{Images: images, TextsAreMine: false,
			HTML: strings.Repeat("\x01", cfg.BuilderReferenceMaxHTMLBytes)},
	})
	require.NoError(t, err)
	return raw
}

// The smallest body a plan request can need is the request itself at every
// cap: no byte of its JSON is left out, and none is counted twice.
func TestTheMinimumReferenceBodyIsTheLargestRequestTheCapsAllow(t *testing.T) {
	for name, cfg := range map[string]config.Config{
		"the defaults":     referenceConfig(3, 3<<20, 512<<10, 1<<20),
		"one tiny image":   referenceConfig(1, 100, 1, 1000),
		"many small":       referenceConfig(7, 50, 20, 300),
		"a cap off by one": referenceConfig(2, 10, 3, 200),
	} {
		t.Run(name, func(t *testing.T) {
			raw := maximalPlanRequest(t, cfg)
			least := MinReferenceBodyBytes(cfg)
			assert.Equal(t, len(raw), least)

			lim := requestLimits{maxBytes: least, maxHistory: 1, plan: true}
			req := httptest.NewRequest(http.MethodPost, PlanPath, strings.NewReader(string(raw)))
			_, err := decodeRequest(httptest.NewRecorder(), req, lim)
			require.NoError(t, err, "the largest request fits the minimum")

			lim.maxBytes = least - 1
			req = httptest.NewRequest(http.MethodPost, PlanPath, strings.NewReader(string(raw)))
			_, err = decodeRequest(httptest.NewRecorder(), req, lim)
			require.ErrorIs(t, err, errBadRequest, "and not a byte less")
		})
	}
}

// A small ordinary cap is no excuse: the request's JSON is counted on its
// own terms, so a body cap that holds the image and a few bytes more does not
// boot.
func TestAReferenceBodyCapThatLeavesNoRoomForTheRequestDoesNotBoot(t *testing.T) {
	cfg := referenceConfig(1, 3000, 1, 1)
	cfg.BuilderReferenceMaxBodyBytes = base64.StdEncoding.EncodedLen(3000) + 7
	err := ValidateConfig(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "BUILDER_REFERENCE_MAX_BODY_BYTES")

	least := MinReferenceBodyBytes(cfg)
	cfg.BuilderReferenceMaxBodyBytes = least - 1
	require.Error(t, ValidateConfig(cfg))
	cfg.BuilderReferenceMaxBodyBytes = least
	require.NoError(t, ValidateConfig(cfg))
}

// The defaults boot.
func TestTheDefaultReferenceCapsBoot(t *testing.T) {
	cfg := referenceConfig(3, 3<<20, 512<<10, 1<<20)
	cfg.BuilderReferenceMaxBodyBytes = 17 << 20
	require.NoError(t, ValidateConfig(cfg))
}
