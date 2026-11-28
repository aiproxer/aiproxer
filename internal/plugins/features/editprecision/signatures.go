package editprecision

import (
	"fmt"
	"regexp"
)

// Built-in signature IDs. Every ID is versioned: changing what a signature
// matches needs a new version, so an outcome label an operator already watches
// never silently changes meaning.
const (
	SignatureClineSearchReplaceMismatch  = "cline.search-replace-mismatch.v1"
	SignatureClineSearchReplaceInexact   = "cline.search-replace-inexact.v1"
	SignatureRooFuzzyMatchMissing        = "roo.fuzzy-match-missing.v1"
	SignatureRooDiffApplyFailed          = "roo.diff-apply-failed.v1"
	SignatureGeminiEditStringNotFound    = "gemini.edit-string-not-found.v1"
	SignatureGeminiOccurrenceMismatch    = "gemini.edit-occurrence-mismatch.v1"
	SignatureGeminiZeroOccurrences       = "gemini.edit-zero-occurrences.v1"
	SignatureAiderUnifiedDiffNoMatch     = "aider.unified-diff-no-match.v1"
	SignatureAiderUnifiedDiffNotUnique   = "aider.unified-diff-not-unique.v1"
	SignatureCrushOldStringNotFound      = "crush.old-string-not-found.v1"
	SignatureCrushOldStringNotUnique     = "crush.old-string-not-unique.v1"
	SignatureOpenCodePatchFuzzyMatch     = "opencode.patch-fuzzy-match.v1"
	SignatureOpenCodeApplyPatchVerify    = "opencode.apply-patch-verify-failed.v1"
	SignatureOpenCodeExpectedLinesAbsent = "opencode.expected-lines-not-found.v1"
	SignatureGenericHunkFailedToApply    = "generic.hunk-failed-to-apply.v1"
)

// signatureSpec pairs a versioned ID with a RE2 expression.
type signatureSpec struct {
	id   string
	expr string
}

// signatureCatalog is the built-in trigger set, evaluated in this order so a
// narrower vendor signature is reported before a generic signature that could
// also match the same text.
//
// Provenance: every expression is a request-side signature of the legacy Python
// edit-precision configuration (config/edit_precision_patterns.yaml,
// request_patterns), except the generic hunk-verification wording, which is that
// file's response_patterns entry for a patch that failed to apply. Model-name
// defaults from the legacy tree are deliberately not carried over: they are not
// evidence that a model accepts a temperature.
var signatureCatalog = []signatureSpec{
	{id: SignatureClineSearchReplaceMismatch, expr: `The\s+SEARCH\s+block.*does\s+not\s+match\s+anything\s+in\s+the\s+file`},
	{id: SignatureClineSearchReplaceInexact, expr: `This\s+is\s+likely\s+because\s+the\s+SEARCH\s+block\s+content\s+doesn't\s+match\s+exactly`},
	{id: SignatureRooFuzzyMatchMissing, expr: `No\s+sufficiently\s+similar\s+match\s+found`},
	{id: SignatureRooDiffApplyFailed, expr: `Unable\s+to\s+apply\s+diff\s+to\s+file`},
	{id: SignatureGeminiEditStringNotFound, expr: `Failed\s+to\s+edit,\s+could\s+not\s+find\s+the\s+string\s+to\s+replace`},
	{id: SignatureGeminiOccurrenceMismatch, expr: `Failed\s+to\s+edit,\s+expected\s+\d+\s+(?:occurrence|occurrences)\s+but\s+found\s+\d+`},
	{id: SignatureGeminiZeroOccurrences, expr: `Failed\s+to\s+edit,\s*0\s+occurrences\s+found`},
	{id: SignatureAiderUnifiedDiffNoMatch, expr: `UnifiedDiffNoMatch:\s+hunk\s+failed\s+to\s+apply`},
	{id: SignatureAiderUnifiedDiffNotUnique, expr: `UnifiedDiffNotUnique:\s+hunk\s+failed\s+to\s+apply`},
	{id: SignatureCrushOldStringNotFound, expr: `old_string\s+not\s+found\s+in\s+content`},
	{id: SignatureCrushOldStringNotUnique, expr: `old_string\s+appears\s+multiple\s+times\s+in\s+the\s+content`},
	{id: SignatureOpenCodePatchFuzzyMatch, expr: `patch\s+contains\s+fuzzy\s+matches\s+\(fuzz\s+level:\s*\d+\)`},
	{id: SignatureOpenCodeApplyPatchVerify, expr: `apply_patch\s+verification\s+failed`},
	{id: SignatureOpenCodeExpectedLinesAbsent, expr: `Failed\s+to\s+find\s+expected\s+lines\s+in`},
	{id: SignatureGenericHunkFailedToApply, expr: `hunk\s+failed\s+to\s+apply`},
}

// signature is one compiled trigger.
type signature struct {
	id      string
	pattern *regexp.Regexp
}

// compileSignatures compiles the built-in catalog once. Harness output is
// matched case-insensitively with "." spanning newlines, as the legacy
// middleware did.
func compileSignatures() ([]signature, error) {
	out := make([]signature, 0, len(signatureCatalog))
	for _, spec := range signatureCatalog {
		pattern, err := regexp.Compile("(?is)" + spec.expr)
		if err != nil {
			return nil, fmt.Errorf("%s: built-in signature %s is invalid: %w", ID, spec.id, err)
		}
		out = append(out, signature{id: spec.id, pattern: pattern})
	}
	return out, nil
}
