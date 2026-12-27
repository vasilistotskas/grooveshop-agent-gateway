package text

import (
	"bytes"
	"encoding/json"
)

// JSON is v as JSON for a reader that is not an HTML page: Redis, or an
// agent. json.Marshal spells "&", "<" and ">" with six bytes each, for a page
// that would embed them, so what is stored would be up to six times as long
// as what was sent. Everything the gateway keeps in Redis is encoded here.
func JSON(v any) ([]byte, error) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}
