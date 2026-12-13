package builderassistant

import (
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
)

// htmlJSONExpansion is the most bytes JSON writes for one byte of an HTML
// file: a control character is \u00XX, and a byte that is no UTF-8 is
// written as �.
const htmlJSONExpansion = 6

// MinReferenceBodyBytes is the smallest body a plan request can need under
// cfg's caps for its reference: every image at its cap as base64, the HTML
// at its cap written as JSON at the most, the JSON the request is made of
// (its keys, quotes and separators, and each image's, as the request
// marshals with empty texts), and the room its own texts (the document's
// key, the message, the locale) have, which is the ordinary request cap.
func MinReferenceBodyBytes(cfg config.Config) int {
	longest := ""
	for _, mediaType := range mediaTypes {
		if len(mediaType) > len(longest) {
			longest = mediaType
		}
	}
	images := make([]referenceImage, cfg.BuilderReferenceMaxImages)
	for i := range images {
		images[i].MediaType = longest
	}
	framing, err := json.Marshal(assistantRequest{
		Mode: modePlan,
		// false, which JSON writes in one byte more than true.
		References: &references{Images: images, TextsAreMine: false},
	})
	if err != nil { // plain strings and booleans always marshal
		panic(fmt.Sprintf("builderassistant: marshaling a request: %v", err))
	}
	return len(framing) +
		cfg.BuilderReferenceMaxImages*
			base64.StdEncoding.EncodedLen(cfg.BuilderReferenceMaxImageBytes) +
		htmlJSONExpansion*cfg.BuilderReferenceMaxHTMLBytes +
		cfg.BuilderAssistantMaxBodyBytes
}

// ValidateConfig refuses a configuration under which a reference inside
// every cap is refused as a generic bad request: the plan route's body cap
// below what its caps need (MinReferenceBodyBytes). A value that would boot
// and then misbehave refuses to boot (.claude/rules/config.md).
func ValidateConfig(cfg config.Config) error {
	if least := MinReferenceBodyBytes(cfg); cfg.BuilderReferenceMaxBodyBytes < least {
		return fmt.Errorf("builderassistant: BUILDER_REFERENCE_MAX_BODY_BYTES "+
			"(%d) is below what BUILDER_REFERENCE_MAX_IMAGES images of "+
			"BUILDER_REFERENCE_MAX_IMAGE_BYTES, BUILDER_REFERENCE_MAX_HTML_BYTES "+
			"of HTML, the request's JSON and its other fields "+
			"(BUILDER_ASSISTANT_MAX_BODY_BYTES) need (%d)",
			cfg.BuilderReferenceMaxBodyBytes, least)
	}
	return nil
}
