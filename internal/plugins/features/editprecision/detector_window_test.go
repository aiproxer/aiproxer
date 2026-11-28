package editprecision

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const (
	// failureText is one high-confidence edit-failure rendering used by the
	// window tables.
	failureText = "apply_patch verification failed: Error: Failed to find expected lines in src/main.go"
	// quietText is a tool output that carries no edit-failure signature.
	quietText = "Command completed successfully."
)

// TestDetect_MessageWindow pins the latest-feedback window for message
// authority: only the newest contiguous run of tool results is read, and a
// terminal user message is read on its own.
func TestDetect_MessageWindow(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	cases := []struct {
		name string
		msgs []aipapi.Message
		want string
	}{
		{
			name: "single fresh tool result",
			msgs: []aipapi.Message{toolCallMessage("c1", "edit"), toolMessage("c1", "edit", failureText)},
			want: SignatureOpenCodeApplyPatchVerify,
		},
		{
			name: "multiple tool results newest first",
			msgs: []aipapi.Message{toolCallMessage("c1", "edit"), toolMessage("c1", "edit", failureText), toolMessage("c2", "edit", quietText)},
			want: SignatureOpenCodeApplyPatchVerify,
		},
		{
			name: "multiple tool results newest last",
			msgs: []aipapi.Message{toolCallMessage("c1", "edit"), toolMessage("c1", "edit", quietText), toolMessage("c2", "edit", failureText)},
			want: SignatureOpenCodeApplyPatchVerify,
		},
		{
			name: "historical failure behind a completed assistant turn",
			msgs: []aipapi.Message{
				toolCallMessage("c1", "edit"),
				toolMessage("c1", "edit", failureText),
				textMessage(aipapi.RoleAssistant, "Fixed the edit."),
			},
			want: "",
		},
		{
			name: "assistant explanation naming an edit failure",
			msgs: []aipapi.Message{
				textMessage(aipapi.RoleAssistant, "The last attempt hit "+failureText+", so I will retry."),
			},
			want: "",
		},
		{
			name: "assistant summary after a user turn",
			msgs: []aipapi.Message{
				toolCallMessage("c1", "edit"),
				toolMessage("c1", "edit", failureText),
				textMessage(aipapi.RoleUser, "carry on"),
				textMessage(aipapi.RoleAssistant, "Working on it."),
			},
			want: "",
		},
		{
			name: "terminal user message forwards the failure",
			msgs: []aipapi.Message{
				toolCallMessage("c1", "edit"),
				toolMessage("c1", "edit", quietText),
				textMessage(aipapi.RoleUser, "the tool said: "+failureText),
			},
			want: SignatureOpenCodeApplyPatchVerify,
		},
		{
			name: "terminal user message without a signature",
			msgs: []aipapi.Message{
				toolCallMessage("c1", "edit"),
				toolMessage("c1", "edit", failureText),
				textMessage(aipapi.RoleUser, "thanks, next task please"),
			},
			want: "",
		},
		{
			name: "non terminal user message is not read",
			msgs: []aipapi.Message{
				textMessage(aipapi.RoleUser, failureText),
				toolCallMessage("c1", "edit"),
				toolMessage("c1", "edit", quietText),
			},
			want: "",
		},
		{
			name: "developer instruction carrying a signature",
			msgs: []aipapi.Message{
				textMessage(aipapi.RoleDeveloper, "Report "+failureText),
				toolCallMessage("c1", "edit"),
				toolMessage("c1", "edit", quietText),
			},
			want: "",
		},
		{
			name: "aider hunk failure in a tool message",
			msgs: []aipapi.Message{
				toolCallMessage("c1", "edit"),
				toolMessage("c1", "edit", "UnifiedDiffNoMatch: hunk failed to apply to file src/app.go!"),
			},
			want: SignatureAiderUnifiedDiffNoMatch,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := detector.Detect(messageCall(tc.msgs...))
			if got.PatternID != tc.want {
				t.Fatalf("pattern ID = %q, want %q", got.PatternID, tc.want)
			}
		})
	}
}

// TestDetect_InstructionsAreNeverScanned proves system and developer
// instructions cannot trigger the feature.
func TestDetect_InstructionsAreNeverScanned(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Instructions: []aipapi.Message{textMessage(aipapi.RoleSystem, failureText)},
		Messages:     []aipapi.Message{toolCallMessage("c1", "edit"), toolMessage("c1", "edit", quietText)},
	}
	if got := mustDetector(t, DefaultLimits()).Detect(call); got.Triggered() {
		t.Fatalf("pattern ID = %q, want no trigger from instructions", got.PatternID)
	}
}

// TestDetect_ItemWindow pins the same window over item authority, including the
// tool-role message item shape and a tool-result item with no payload.
func TestDetect_ItemWindow(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	cases := []struct {
		name  string
		items []aipapi.Item
		want  string
	}{
		{
			name: "fresh tool result item",
			items: []aipapi.Item{
				{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "edit"}},
				itemToolResult("c1", "edit", failureText),
			},
			want: SignatureOpenCodeApplyPatchVerify,
		},
		{
			name: "tool result item without a payload keeps the window open",
			items: []aipapi.Item{
				itemToolResult("c0", "edit", failureText),
				{Kind: aipapi.ItemKindToolResult},
				itemToolResult("c1", "edit", quietText),
			},
			want: SignatureOpenCodeApplyPatchVerify,
		},
		{
			name: "historical failure behind an assistant message item",
			items: []aipapi.Item{
				{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "edit"}},
				itemToolResult("c1", "edit", failureText),
				itemText(aipapi.RoleAssistant, "Fixed the edit."),
			},
			want: "",
		},
		{
			name: "reasoning item ends the window",
			items: []aipapi.Item{
				itemToolResult("c1", "edit", failureText),
				{Kind: aipapi.ItemKindReasoning},
			},
			want: "",
		},
		{
			name: "terminal user message item forwards the failure",
			items: []aipapi.Item{
				{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "edit"}},
				itemToolResult("c1", "edit", quietText),
				itemText(aipapi.RoleUser, failureText),
			},
			want: SignatureOpenCodeApplyPatchVerify,
		},
		{
			name: "tool role message item carries the tool result text",
			items: []aipapi.Item{
				{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "edit"}},
				{
					Kind: aipapi.ItemKindMessage,
					Role: aipapi.RoleTool,
					Content: []aipapi.ContentPart{
						{Kind: aipapi.ContentPartToolResult, Text: failureText},
					},
				},
			},
			want: SignatureOpenCodeApplyPatchVerify,
		},
		{
			name: "tool result item parts carry the failure text",
			items: []aipapi.Item{
				{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
					CallID: "c1",
					Name:   "edit",
					Parts:  []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: failureText}},
				}},
			},
			want: SignatureOpenCodeApplyPatchVerify,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := detector.Detect(aipapi.Call{Items: tc.items})
			if got.PatternID != tc.want {
				t.Fatalf("pattern ID = %q, want %q", got.PatternID, tc.want)
			}
		})
	}
}

// TestDetect_ItemAuthorityWins proves Messages and Items are never scanned as
// two independent histories: an empty but non-nil item slice is authoritative.
func TestDetect_ItemAuthorityWins(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	call := aipapi.Call{
		Items:    []aipapi.Item{},
		Messages: []aipapi.Message{toolCallMessage("c1", "edit"), toolMessage("c1", "edit", failureText)},
	}
	if got := detector.Detect(call); got.Triggered() {
		t.Fatalf("pattern ID = %q, want no trigger from Messages under item authority", got.PatternID)
	}
}

// TestDetect_ToolCallIDWithoutResultName proves the decision does not depend on
// a result name: many harnesses send only the tool-call ID.
func TestDetect_ToolCallIDWithoutResultName(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	named := aipapi.Call{Messages: []aipapi.Message{toolCallMessage("c1", "edit"), toolMessage("c1", "edit", failureText)}}
	unnamed := aipapi.Call{Messages: []aipapi.Message{toolCallMessage("c1", "edit"), toolMessage("c1", "", failureText)}}
	gotNamed, gotUnnamed := detector.Detect(named), detector.Detect(unnamed)
	if gotNamed != gotUnnamed {
		t.Fatalf("named result gave %+v, unnamed gave %+v", gotNamed, gotUnnamed)
	}
	if !gotUnnamed.Triggered() {
		t.Fatal("unnamed result did not trigger")
	}
}

// TestDetect_PerResultBudget pins the bounded trailing inspection: an oversized
// output is read from its end, because harnesses put the failure message last.
func TestDetect_PerResultBudget(t *testing.T) {
	t.Parallel()
	limits := DefaultLimits()
	detector := mustDetector(t, limits)
	tail := strings.Repeat("x", 20000) + "\n" + failureText
	head := failureText + "\n" + strings.Repeat("x", 20000)
	cases := []struct {
		name    string
		text    string
		want    string
		limited bool
	}{
		{name: "signature at the end of an oversized output", text: tail, want: SignatureOpenCodeApplyPatchVerify, limited: true},
		{name: "signature only at the head of an oversized output", text: head, want: "", limited: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if len(tc.text) <= limits.MaxScanBytesPerResult {
				t.Fatalf("fixture is not oversized: %d bytes", len(tc.text))
			}
			got := detector.Detect(messageCall(toolMessage("c1", "edit", tc.text)))
			if got.PatternID != tc.want {
				t.Fatalf("pattern ID = %q, want %q", got.PatternID, tc.want)
			}
			if got.ScanLimitReached != tc.limited {
				t.Fatalf("ScanLimitReached = %v, want %v", got.ScanLimitReached, tc.limited)
			}
		})
	}
}

// TestDetect_TotalBudget pins that the total byte budget is spent newest first
// and that running out of it is reported, not silently treated as no trigger.
func TestDetect_TotalBudget(t *testing.T) {
	t.Parallel()
	limits := DefaultLimits()
	detector := mustDetector(t, limits)
	quiet := strings.Repeat("x", 8000)
	t.Run("budget exhausted before the oldest entry", func(t *testing.T) {
		t.Parallel()
		call := messageCall(
			toolMessage("c1", "edit", strings.Repeat("x", 30000)),
			toolMessage("c2", "edit", quiet),
			toolMessage("c3", "edit", quiet),
		)
		got := detector.Detect(call)
		if got.Triggered() {
			t.Fatalf("pattern ID = %q, want no trigger", got.PatternID)
		}
		if !got.ScanLimitReached {
			t.Fatal("ScanLimitReached = false, want true after exhausting the total budget")
		}
	})
	t.Run("newest entries are inspected first", func(t *testing.T) {
		t.Parallel()
		call := messageCall(
			toolMessage("c1", "edit", strings.Repeat("x", 30000)),
			toolMessage("c2", "edit", quiet),
			toolMessage("c3", "edit", quiet+"\n"+failureText),
		)
		got := detector.Detect(call)
		if got.PatternID != SignatureOpenCodeApplyPatchVerify {
			t.Fatalf("pattern ID = %q, want %q", got.PatternID, SignatureOpenCodeApplyPatchVerify)
		}
	})
}

// TestDetect_RecentItemLimit pins max_recent_items: it counts feedback entries
// from the newest backwards.
func TestDetect_RecentItemLimit(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, Limits{MaxRecentItems: 1, MaxScanBytesPerResult: 8192, MaxTotalScanBytes: 16384})
	newestQuiet := messageCall(
		toolMessage("c1", "edit", failureText),
		toolMessage("c2", "edit", quietText),
	)
	got := detector.Detect(newestQuiet)
	if got.Triggered() {
		t.Fatalf("pattern ID = %q, want no trigger beyond max_recent_items", got.PatternID)
	}
	if !got.ScanLimitReached {
		t.Fatal("ScanLimitReached = false, want true when max_recent_items hides an entry")
	}
	newestLoud := messageCall(
		toolMessage("c1", "edit", quietText),
		toolMessage("c2", "edit", failureText),
	)
	if got := detector.Detect(newestLoud); got.PatternID != SignatureOpenCodeApplyPatchVerify {
		t.Fatalf("pattern ID = %q, want %q inside max_recent_items", got.PatternID, SignatureOpenCodeApplyPatchVerify)
	}
}

// TestDetect_ReportsTheNewestMatchingEntry pins which pattern ID wins when two
// entries carry different signatures: the newest entry is reported.
func TestDetect_ReportsTheNewestMatchingEntry(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	call := messageCall(
		toolMessage("c1", "edit", "UnifiedDiffNoMatch: hunk failed to apply to file src/app.go!"),
		toolMessage("c2", "edit", "Failed to edit, 0 occurrences found"),
	)
	if got := detector.Detect(call); got.PatternID != SignatureGeminiZeroOccurrences {
		t.Fatalf("pattern ID = %q, want %q", got.PatternID, SignatureGeminiZeroOccurrences)
	}
}
