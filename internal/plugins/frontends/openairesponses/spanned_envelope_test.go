package openairesponses

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/stretchr/testify/require"
)

// inputLayoutForTest mirrors the frontendpipe history capture: it records
// the top-level input array span and each item span from one scanner pass.
type inputLayoutForTest struct {
	field string
	span  jsonshape.Span
	items []jsonshape.Span
	depth int
}

func (f *inputLayoutForTest) onEvent(e jsonshape.Event) error {
	switch e.Type {
	case jsonshape.EventObjectStart, jsonshape.EventArrayStart:
		f.depth++
	case jsonshape.EventObjectEnd, jsonshape.EventArrayEnd:
		f.depth--
	}
	complete := func() bool {
		switch e.Type {
		case jsonshape.EventObjectEnd, jsonshape.EventArrayEnd, jsonshape.EventString,
			jsonshape.EventNumber, jsonshape.EventTrue, jsonshape.EventFalse, jsonshape.EventNull:
			return true
		}
		return false
	}
	if e.TopLevel && e.Key == f.field && complete() {
		f.span = e.Span
	}
	if f.depth == 2 && !e.TopLevel && len(e.Path) == 1 && e.Path[0] == f.field && complete() {
		f.items = append(f.items, e.Span)
	}
	return nil
}

func findInputLayout(tb testing.TB, body []byte) (jsonshape.Span, []jsonshape.Span) {
	tb.Helper()
	layout := &inputLayoutForTest{field: "input"}
	limits := jsonshape.Limits{MaxBytes: 64 << 20}.Normalized(jsonshape.RequestEnvelopeLimits())
	scanner := jsonshape.NewScanner(context.Background(), limits,
		jsonshape.WithEventHandler(jsonshape.EventHandlerFunc(layout.onEvent)))
	require.NoError(tb, scanner.Feed(body))
	_, err := scanner.Finish()
	require.NoError(tb, err)
	return layout.span, layout.items
}

// TestDecodeCreateRequestSpannedEnvelopeEquivalence pins the capture-spanned
// envelope decode to the plain whole-body decode on syntax-valid bodies:
// identical decoded calls and identical error text, including the typed
// envelope failure that must fall back to the original body for its error.
func TestDecodeCreateRequestSpannedEnvelopeEquivalence(t *testing.T) {
	t.Parallel()
	input := `"input":[{"role":"user","content":"hi"},{"role":"assistant","content":"yo"},{"role":"user","content":"again"}]`
	cases := []struct {
		name string
		body string
	}{
		{name: "valid with extras", body: `{"model":"m",` + input + `,"x_custom":{"a":1},"temperature":0.5}`},
		{name: "background true", body: `{"model":"m","background":true,` + input + `}`},
		{name: "background wrong type", body: `{"model":"m","background":"yes",` + input + `}`},
		{name: "duplicate background", body: `{"model":"m","background":true,"background":false,` + input + `}`},
		{name: "folded model", body: `{"Model":"m",` + input + `}`},
		{name: "duplicate model", body: `{"model":"first","model":"second",` + input + `}`},
		{name: "typed envelope field error", body: `{"model":"m","temperature":"hot",` + input + `}`},
		{name: "typed envelope field error after input", body: `{"model":"m",` + input + `,"temperature":"hot"}`},
		{name: "folded Input override", body: `{"model":"m",` + input + `,"Input":"override"}`},
		{name: "folded Input empty", body: `{"model":"m",` + input + `,"Input":[]}`},
		{name: "folded Input first", body: `{"Input":"first","model":"m",` + input + `}`},
		{name: "duplicate input exact", body: `{"model":"m","input":[{"role":"user","content":"first"}],"input":[{"role":"user","content":"second"}]}`},
		{name: "empty input", body: `{"model":"m","input":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(tc.body)
			validCarrier := func() bool { return true }
			plain, _, errPlain := decodeCreateRequest(body, DecodeOptions{RouteSelector: "stub:m"}, nil, validCarrier)

			span, items := findInputLayout(t, body)
			spanned, _, errSpanned := decodeCreateRequest(body, DecodeOptions{
				RouteSelector: "stub:m",
				historySpan:   span,
				historyItems:  items,
			}, nil, validCarrier)

			require.Equal(t, spannedErrText(errPlain), spannedErrText(errSpanned))
			if errPlain != nil {
				return
			}
			require.Equal(t, plain.Model, spanned.Model)
			require.Equal(t, plain.Call, spanned.Call)
		})
	}
}

func spannedErrText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// TestSpannedResponsesEnvelopeGuards covers the splice precondition checks:
// unusable capture layouts must decline to the plain whole-body decode.
func TestSpannedResponsesEnvelopeGuards(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"m","input":[{"role":"user","content":"hi"}]}`)
	span, items := findInputLayout(t, body)
	require.NotEmpty(t, items)

	_, ok := spannedResponsesEnvelope(body, DecodeOptions{})
	require.False(t, ok, "no items must decline")

	bogus := DecodeOptions{historySpan: span, historyItems: []jsonshape.Span{{Offset: int64(len(body)) + 10, Length: 4}}}
	_, ok = spannedResponsesEnvelope(body, bogus)
	require.False(t, ok, "out-of-range item must decline")

	_, ok = spannedResponsesEnvelope(body, DecodeOptions{historySpan: span, historyItems: items})
	require.True(t, ok)
}
