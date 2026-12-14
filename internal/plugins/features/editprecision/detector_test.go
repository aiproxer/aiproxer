package editprecision

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestSignatureCatalog pins the built-in trigger set: every ID is versioned and
// unique, and every expression compiles as RE2.
func TestSignatureCatalog(t *testing.T) {
	t.Parallel()
	require := func(ok bool, format string, args ...any) {
		t.Helper()
		if !ok {
			t.Fatalf(format, args...)
		}
	}
	seen := make(map[string]bool, len(signatureCatalog))
	for _, spec := range signatureCatalog {
		require(spec.id != "", "signature ID must not be empty")
		require(strings.HasSuffix(spec.id, ".v1"), "signature ID %q must carry a version suffix", spec.id)
		require(!seen[spec.id], "signature ID %q is duplicated", spec.id)
		seen[spec.id] = true
		require(spec.expr != "", "signature %q must carry an expression", spec.id)
	}
	compiled, err := compileSignatures()
	require(err == nil, "compileSignatures: %v", err)
	require(len(compiled) == len(signatureCatalog), "compiled %d signatures, catalog has %d", len(compiled), len(signatureCatalog))
}

// TestDetect_SignatureFixtures is the detector's acceptance table for the
// high-confidence edit-failure wording. Each row records where the signature
// came from in the legacy Python tree; the sample text around it is a
// representative harness rendering of the same failure, not a captured payload.
func TestDetect_SignatureFixtures(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	cases := []struct {
		name       string
		provenance string
		text       string
		want       string
	}{
		{
			name:       "cline SEARCH block does not match",
			provenance: "legacy config/edit_precision_patterns.yaml:3",
			text:       "The SEARCH block:\n<<<<<<< SEARCH\nold line\n=======\nnew line\n>>>>>>> REPLACE\ndoes not match anything in the file.\nPlease rewrite the SEARCH block to match the file content exactly.",
			want:       SignatureClineSearchReplaceMismatch,
		},
		{
			name:       "cline SEARCH block inexact",
			provenance: "legacy config/edit_precision_patterns.yaml:4",
			text:       "This is likely because the SEARCH block content doesn't match exactly.",
			want:       SignatureClineSearchReplaceInexact,
		},
		{
			name:       "roo fuzzy match missing",
			provenance: "legacy config/edit_precision_patterns.yaml:6",
			text:       "No sufficiently similar match found at line 42 (nearest match was 61% similar).",
			want:       SignatureRooFuzzyMatchMissing,
		},
		{
			name:       "roo diff apply failed",
			provenance: "legacy config/edit_precision_patterns.yaml:7",
			text:       "Unable to apply diff to file: src/app/service.go",
			want:       SignatureRooDiffApplyFailed,
		},
		{
			name:       "gemini edit string not found",
			provenance: "legacy config/edit_precision_patterns.yaml:9",
			text:       "Failed to edit, could not find the string to replace.",
			want:       SignatureGeminiEditStringNotFound,
		},
		{
			name:       "gemini occurrence mismatch singular",
			provenance: "legacy config/edit_precision_patterns.yaml:10",
			text:       "Failed to edit, expected 1 occurrence but found 3.",
			want:       SignatureGeminiOccurrenceMismatch,
		},
		{
			name:       "gemini occurrence mismatch plural",
			provenance: "legacy config/edit_precision_patterns.yaml:10",
			text:       "Failed to edit, expected 2 occurrences but found 1.",
			want:       SignatureGeminiOccurrenceMismatch,
		},
		{
			name:       "gemini zero occurrences",
			provenance: "legacy config/edit_precision_patterns.yaml:11",
			text:       "Failed to edit, 0 occurrences found for old_string.",
			want:       SignatureGeminiZeroOccurrences,
		},
		{
			name:       "aider unified diff no match",
			provenance: "legacy config/edit_precision_patterns.yaml:13",
			text:       "UnifiedDiffNoMatch: hunk failed to apply to file src/main.py!",
			want:       SignatureAiderUnifiedDiffNoMatch,
		},
		{
			name:       "aider unified diff not unique",
			provenance: "legacy config/edit_precision_patterns.yaml:14",
			text:       "UnifiedDiffNotUnique: hunk failed to apply to file src/main.py!",
			want:       SignatureAiderUnifiedDiffNotUnique,
		},
		{
			name:       "crush old_string not found",
			provenance: "legacy config/edit_precision_patterns.yaml:16",
			text:       "old_string not found in content",
			want:       SignatureCrushOldStringNotFound,
		},
		{
			name:       "crush old_string appears multiple times",
			provenance: "legacy config/edit_precision_patterns.yaml:17",
			text:       "old_string appears multiple times in the content",
			want:       SignatureCrushOldStringNotUnique,
		},
		{
			name:       "opencode patch fuzzy match",
			provenance: "legacy config/edit_precision_patterns.yaml:19",
			text:       "patch contains fuzzy matches (fuzz level: 2)",
			want:       SignatureOpenCodePatchFuzzyMatch,
		},
		{
			name:       "opencode apply_patch verification failed",
			provenance: "legacy config/edit_precision_patterns.yaml:21; sample shape from legacy tests/unit/core/services/test_edit_precision_middleware.py:17-23",
			text:       "apply_patch verification failed: Error: Failed to find expected lines in /repo/src/strategies/faber.py:\n        f\"trail={params.position_trail_mode}|\"",
			want:       SignatureOpenCodeApplyPatchVerify,
		},
		{
			name:       "opencode expected lines not found",
			provenance: "legacy config/edit_precision_patterns.yaml:22",
			text:       "Error: Failed to find expected lines in /tmp/work/main.go:\n\treturn nil",
			want:       SignatureOpenCodeExpectedLinesAbsent,
		},
		{
			name:       "generic hunk failed to apply",
			provenance: "legacy config/edit_precision_patterns.yaml:28",
			text:       "patch: hunk failed to apply at line 12",
			want:       SignatureGenericHunkFailedToApply,
		},
		{
			name:       "case insensitive rendering",
			provenance: "legacy middleware compiled with re.IGNORECASE (legacy src/core/services/edit_precision_middleware.py:75)",
			text:       "APPLY_PATCH VERIFICATION FAILED",
			want:       SignatureOpenCodeApplyPatchVerify,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := messageCall(toolMessage("call_1", "edit", tc.text))
			got := detector.Detect(call)
			if got.PatternID != tc.want {
				t.Fatalf("pattern ID = %q, want %q (provenance %s)", got.PatternID, tc.want, tc.provenance)
			}
			if !got.Triggered() {
				t.Fatal("Triggered() = false for a matched signature")
			}
		})
	}
}

// TestDetect_NonTriggers pins what must never raise a trigger: ordinary agent
// failures and bare error words carry no edit-failure evidence.
func TestDetect_NonTriggers(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	cases := []struct {
		name string
		text string
	}{
		{name: "test failure", text: "--- FAIL: TestApply (0.00s)\n    apply_test.go:42: expected 2 edits, got 3\nFAIL"},
		{name: "compile failure", text: "# github.com/example/app\n./main.go:10:2: undefined: applyEdit"},
		{name: "shell error", text: "bash: cd: /nonexistent: No such file or directory\nexit status 1"},
		{name: "command not found", text: "apply_patch: command not found"},
		{name: "model refusal", text: "I'm sorry, but I can't help with that request."},
		{name: "bare error word", text: "error"},
		{name: "generic tool error", text: "Error: tool execution failed with the following error: permission denied"},
		{name: "successful edit", text: "Successfully applied 1 edit to src/main.go"},
		{name: "empty output", text: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := detector.Detect(messageCall(toolMessage("call_1", "edit", tc.text)))
			if got.Triggered() {
				t.Fatalf("pattern ID = %q, want no trigger", got.PatternID)
			}
			if got.ScanLimitReached {
				t.Fatal("ScanLimitReached = true for an input inside the default budget")
			}
		})
	}
}

// TestDetect_MalformedStructuredContent proves a tool result the canonical layer
// cannot interpret neither panics nor blocks: the detector only ever reads text.
func TestDetect_MalformedStructuredContent(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	cases := []struct {
		name string
		call aipapi.Call
		want string
	}{
		{
			name: "unterminated JSON object",
			call: aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c1", RawOutput: true, Output: `{"output": "apply_patch`}}}},
			want: "",
		},
		{
			name: "raw non JSON content carrying a signature",
			call: aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c1", RawOutput: true, Output: `apply_patch verification failed`}}}},
			want: SignatureOpenCodeApplyPatchVerify,
		},
		{
			name: "structured content carrying a signature",
			call: aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c1", RawOutput: true, Output: `{"error":"Failed to edit, 0 occurrences found"}`}}}},
			want: SignatureGeminiZeroOccurrences,
		},
		{
			name: "tool result item without a payload",
			call: aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: nil}}},
			want: "",
		},
		{
			name: "tool result item with an empty tool result",
			call: aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{}}}},
			want: "",
		},
		{
			name: "tool message without parts",
			call: aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleTool}}},
			want: "",
		},
		{
			name: "unknown item kind",
			call: aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKind("mystery")}}},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := detector.Detect(tc.call)
			if got.PatternID != tc.want {
				t.Fatalf("pattern ID = %q, want %q", got.PatternID, tc.want)
			}
		})
	}
}

// TestDetect_EmptyCall proves a request with no trajectory is inert.
func TestDetect_EmptyCall(t *testing.T) {
	t.Parallel()
	got := mustDetector(t, DefaultLimits()).Detect(aipapi.Call{})
	if got.Triggered() || got.ScanLimitReached {
		t.Fatalf("zero call produced %+v, want an inert detection", got)
	}
}

// TestNewDetector_RejectsInvalidLimits pins the constructor's limit contract.
func TestNewDetector_RejectsInvalidLimits(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		limits Limits
	}{
		{name: "zero items", limits: Limits{MaxScanBytesPerResult: 8192, MaxTotalScanBytes: 16384}},
		{name: "negative items", limits: Limits{MaxRecentItems: -1, MaxScanBytesPerResult: 8192, MaxTotalScanBytes: 16384}},
		{name: "zero per result", limits: Limits{MaxRecentItems: 8, MaxTotalScanBytes: 16384}},
		{name: "negative per result", limits: Limits{MaxRecentItems: 8, MaxScanBytesPerResult: -8, MaxTotalScanBytes: 16384}},
		{name: "zero total", limits: Limits{MaxRecentItems: 8, MaxScanBytesPerResult: 8192}},
		{name: "negative total", limits: Limits{MaxRecentItems: 8, MaxScanBytesPerResult: 8192, MaxTotalScanBytes: -16384}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewDetector(tc.limits); err == nil {
				t.Fatalf("NewDetector(%+v) returned no error", tc.limits)
			}
		})
	}
}

// TestDefaultLimits pins the documented defaults.
func TestDefaultLimits(t *testing.T) {
	t.Parallel()
	got := DefaultLimits()
	want := Limits{MaxRecentItems: 8, MaxScanBytesPerResult: 8192, MaxTotalScanBytes: 16384}
	if got != want {
		t.Fatalf("DefaultLimits() = %+v, want %+v", got, want)
	}
}

// TestDetect_Deterministic proves the same request always yields the same
// decision, so a replayed request may repeat the same override.
func TestDetect_Deterministic(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	call := messageCall(
		toolMessage("c1", "edit", "ok"),
		toolMessage("c2", "edit", "patch contains fuzzy matches (fuzz level: 1)"),
	)
	first := detector.Detect(call)
	for i := range 20 {
		if got := detector.Detect(call); got != first {
			t.Fatalf("iteration %d gave %+v, first gave %+v", i, got, first)
		}
	}
}

// TestDetect_Concurrent reuses one detector from parallel subtests that scan
// different calls, and requires every subtest to keep its own decision. It is a
// shared-state test, not a race-detector substitute.
func TestDetect_Concurrent(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	cases := []struct {
		name string
		text string
		want string
	}{
		{name: "opencode", text: "apply_patch verification failed: boom", want: SignatureOpenCodeApplyPatchVerify},
		{name: "quiet", text: "all good", want: ""},
		{name: "aider", text: "UnifiedDiffNoMatch: hunk failed to apply", want: SignatureAiderUnifiedDiffNoMatch},
		{name: "partial wording", text: "0 occurrences found elsewhere", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := messageCall(toolMessage("c1", "edit", tc.text))
			for range 50 {
				if got := detector.Detect(call); got.PatternID != tc.want {
					t.Fatalf("text %q gave pattern ID %q, want %q", tc.text, got.PatternID, tc.want)
				}
			}
		})
	}
}

// mustDetector builds a detector or fails the test.
func mustDetector(t *testing.T, limits Limits) *Detector {
	t.Helper()
	detector, err := NewDetector(limits)
	if err != nil {
		t.Fatalf("NewDetector(%+v): %v", limits, err)
	}
	return detector
}

// messageCall builds an item-authority call whose trajectory is msgs.
func messageCall(msgs ...aipapi.Message) aipapi.Call {
	items := make([]aipapi.Item, 0, len(msgs))
	for i, msg := range msgs {
		content := make([]aipapi.ContentPart, 0, len(msg.Parts))
		for _, p := range msg.Parts {
			switch p.Kind {
			case aipapi.PartText:
				content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: p.Text, TextBlob: p.TextBlob})
			case aipapi.PartToolResult:
				content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: p.Text, TextBlob: p.TextBlob})
			case aipapi.PartJSON:
				var ann *aipapi.AnnotationPart
				if len(p.Content) > 0 {
					ann = &aipapi.AnnotationPart{Type: "json_content", Data: p.Content}
				}
				content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: string(p.Content), Annotation: ann})
			default:
				if p.Text != "" {
					content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: p.Text})
				}
			}
		}
		items = append(items, aipapi.Item{Kind: aipapi.ItemKindMessage, ID: fmt.Sprintf("msg-%d", i), Status: aipapi.ItemStatusCompleted, Role: msg.Role, Content: content})
	}
	return aipapi.Call{Items: items}
}

// toolMessage builds one RoleTool message carrying one tool result.
func toolMessage(callID, name, text string) aipapi.Message {
	return aipapi.Message{
		Role: aipapi.RoleTool,
		Parts: []aipapi.Part{{
			Kind:       aipapi.PartToolResult,
			ToolCallID: callID,
			ToolName:   name,
			Text:       text,
		}},
	}
}

// textMessage builds one message of role with a single text part.
func textMessage(role aipapi.Role, text string) aipapi.Message {
	return aipapi.Message{Role: role, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: text}}}
}

// toolCallMessage builds one assistant message carrying a single tool call.
func toolCallMessage(callID, name string) aipapi.Message {
	return aipapi.Message{
		Role: aipapi.RoleAssistant,
		Parts: []aipapi.Part{{
			Kind:       aipapi.PartJSON,
			ToolCallID: callID,
			ToolName:   name,
			Content:    []byte(`{"input":"x"}`),
		}},
	}
}

// itemText builds one message item of role with a single text content part.
func itemText(role aipapi.Role, text string) aipapi.Item {
	return aipapi.Item{
		Kind:    aipapi.ItemKindMessage,
		Role:    role,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
	}
}

// itemToolResult builds one tool-result item carrying output.
func itemToolResult(callID, name, output string) aipapi.Item {
	return aipapi.Item{
		Kind:       aipapi.ItemKindToolResult,
		ToolResult: &aipapi.ToolResultItem{CallID: callID, Name: name, Output: output},
	}
}
