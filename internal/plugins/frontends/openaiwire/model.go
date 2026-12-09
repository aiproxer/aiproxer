package openaiwire

import (
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// ModelFromExtensions returns the wire model string stored under extKey during decode.
func ModelFromExtensions(c *aipapi.Call, extKey string) string {
	if c == nil || c.Extensions == nil || extKey == "" {
		return ""
	}
	raw, ok := c.Extensions[extKey]
	if !ok || len(raw) == 0 {
		return ""
	}
	var s string
	if jsoncodec.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	return ""
}
