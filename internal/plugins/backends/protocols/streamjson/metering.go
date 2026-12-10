package streamjson

import "github.com/aiproxer/aiproxer/internal/core/metering"

// InputSummary counts provider text bytes without retaining either the
// original payload or its temporary projection spelling in the summary.
type InputSummary struct {
	metering.PreparedInputSummaryBuilder
	fragments Fragments
}

func NewInputSummary(method string, fragments Fragments) InputSummary {
	return InputSummary{PreparedInputSummaryBuilder: metering.NewPreparedInputSummaryBuilder(method), fragments: fragments}
}

func (s *InputSummary) AddText(text string) { s.AddTextBytes(s.fragments.TextLen(text)) }
