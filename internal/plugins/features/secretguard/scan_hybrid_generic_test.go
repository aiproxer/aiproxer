package secretguard

import (
	"context"
	"errors"
	"strings"
	"testing"

	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/secretguard"
)

// genericPositionalFake is a non-engine sdk.PositionalMatcher whose
// authoritative ScanString result deliberately differs from what
// ScanOccurrences can represent positionally.
type genericPositionalFake struct {
	findings    []sdk.Finding
	err         error
	occurrences []sdk.PositionalOccurrence
}

func (m genericPositionalFake) ScanBytes(context.Context, []byte) ([]sdk.Finding, error) {
	return m.findings, m.err
}

func (m genericPositionalFake) ScanString(context.Context, string) ([]sdk.Finding, error) {
	return m.findings, m.err
}

func (m genericPositionalFake) RedactBytes(_ context.Context, input []byte) ([]byte, []sdk.Finding, error) {
	return append([]byte(nil), input...), m.findings, m.err
}

func (m genericPositionalFake) RedactString(_ context.Context, input string) (string, []sdk.Finding, error) {
	return input, m.findings, m.err
}

func (m genericPositionalFake) ScanOccurrences([]byte) []sdk.PositionalOccurrence {
	return m.occurrences
}

var errGenericScanString = errors.New("generic scanstring failure")

// Claim: a hybrid text scan through a generic sdk.PositionalMatcher stays
// fail-closed — the Matcher contract (ScanString) error propagates instead
// of being bypassed by deriving findings from ScanOccurrences alone.
func TestScanLogicalFragment_HybridGenericPositionalMatcherScanStringErrorPropagates(t *testing.T) {
	t.Parallel()

	fragment := LogicalFragment{
		Location:  "items[0].content[0]",
		Kind:      FragmentText,
		Text:      "credential=accepted-request-secret",
		privateID: "fragment[0]",
	}
	matcher := genericPositionalFake{err: errGenericScanString}
	var out scanOutcome
	err := scanLogicalFragment(t.Context(), fragment, matcher, modeScan, &out, nil, true)
	if !errors.Is(err, errGenericScanString) {
		t.Fatalf("ScanString error lost: err=%v findings=%+v", err, out.Findings)
	}
	if len(out.Findings) != 0 {
		t.Fatalf("findings on error = %+v, want none", out.Findings)
	}
}

// Claim: a generic positional matcher's ScanString findings that have no
// positional representation keep their full count (uncovered), matching the
// pre-fusion collectExactPrivateFindings semantics.
func TestScanLogicalFragment_HybridGenericPositionalMatcherPreservesUncoveredFinding(t *testing.T) {
	t.Parallel()

	const secret = "accepted-request-secret"
	text := "credential=" + secret
	start := strings.Index(text, secret)
	finding := sdk.Finding{
		SecretRefName:   "accepted-key",
		SourceCategory:  sdk.SourceCategoryRequestCred,
		OccurrenceCount: 2,
	}
	occurrence := sdk.PositionalOccurrence{
		Start: start,
		End:   start + len(secret),
		Finding: sdk.Finding{
			SecretRefName:   "accepted-key",
			SourceCategory:  sdk.SourceCategoryRequestCred,
			OccurrenceCount: 1,
		},
	}
	fragment := LogicalFragment{
		Location:  "items[0].content[0]",
		Kind:      FragmentText,
		Text:      text,
		privateID: "fragment[0]",
	}
	matcher := genericPositionalFake{
		findings:    []sdk.Finding{finding},
		occurrences: []sdk.PositionalOccurrence{occurrence},
	}
	var out scanOutcome
	if err := scanLogicalFragment(t.Context(), fragment, matcher, modeScan, &out, nil, true); err != nil {
		t.Fatal(err)
	}
	if len(out.Findings) != 1 || out.Findings[0].OccurrenceCount != 2 {
		t.Fatalf("findings = %+v, want one finding with count 2", out.Findings)
	}
	if len(out.exactPrivateFindings) != 1 {
		t.Fatalf("exact private findings = %+v, want one group", out.exactPrivateFindings)
	}
	private := out.exactPrivateFindings[0]
	if len(private.occurrences) != 1 || private.uncoveredCount != 1 {
		t.Fatalf("private occurrences=%d uncovered=%d, want 1 and 1", len(private.occurrences), private.uncoveredCount)
	}
}
