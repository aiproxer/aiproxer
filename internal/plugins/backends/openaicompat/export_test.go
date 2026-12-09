package openaicompat

import (
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicaps"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// HostedCaps exposes the standard hosted capabilities for test suites.
func HostedCaps() aipapi.BackendCaps {
	return openaicaps.HostedFull
}
