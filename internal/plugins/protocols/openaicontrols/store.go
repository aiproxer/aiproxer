package openaicontrols

import "github.com/aiproxer/aiproxer/internal/capabilityfacts"

// ResponsesStore is the negotiated call extension for an explicit Responses storage opt-out.
const ResponsesStore = capabilityfacts.RequiredResponsesStore

// BestEffortResponsesStore is the best-effort carrier for a Responses storage opt-out.
const BestEffortResponsesStore = capabilityfacts.ResponsesStore

const (
	ResponsesTruncation         = capabilityfacts.ResponsesTruncation
	RequiredResponsesTruncation = capabilityfacts.RequiredResponsesTruncation
)
