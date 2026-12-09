package openaicontrols

import "github.com/aiproxer/aiproxer/internal/capabilityfacts"

// ResponsesStore is the negotiated call extension for an explicit Responses storage opt-out.
const ResponsesStore = "openairesponses.store"

const (
	ResponsesTruncation         = capabilityfacts.ResponsesTruncation
	RequiredResponsesTruncation = capabilityfacts.RequiredResponsesTruncation
)
