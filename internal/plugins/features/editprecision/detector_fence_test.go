package editprecision

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// fencedUserMessage builds a terminal user message whose single text part is
// text.
func fencedUserMessage(text string) []aipapi.Message {
	return []aipapi.Message{textMessage(aipapi.RoleUser, text)}
}

// TestDetect_TerminalUserFence proves R5's "never match code blocks" rule on the
// terminal-user path: user-authored prose is read, a fenced code block is not.
// A user who pastes a fenced error log must not lower the temperature.
func TestDetect_TerminalUserFence(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	cases := []struct {
		name string
		text string
		want string
	}{
		{
			name: "signature inside a backtick fence",
			text: "This is what the tool printed:\n\n```\n" + failureText + "\n```\n",
			want: "",
		},
		{
			name: "signature inside a tilde fence",
			text: "This is what the tool printed:\n\n~~~text\n" + failureText + "\n~~~\n",
			want: "",
		},
		{
			name: "signature inside an indented fence",
			text: "Pasted log:\n  ```\n  " + failureText + "\n  ```\n",
			want: "",
		},
		{
			name: "same signature outside any fence",
			text: "The tool said: " + failureText + "\nPlease try again.\n",
			want: SignatureOpenCodeApplyPatchVerify,
		},
		{
			name: "unterminated fence treats everything after its opening line as code",
			text: "```\n" + failureText + "\nand the log continues\n",
			want: "",
		},
		{
			name: "signature after a closed fence still triggers",
			text: "```\nno signature here\n```\nand then: " + failureText + "\n",
			want: SignatureOpenCodeApplyPatchVerify,
		},
		{
			name: "a longer fence is not closed by a shorter marker line",
			text: "````\n```\n" + failureText + "\n```\n````\n",
			want: "",
		},
		{
			name: "an inline triple backtick does not open a fence",
			text: "The prefix ```" + failureText + " appeared in the log\n",
			want: SignatureOpenCodeApplyPatchVerify,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := detector.Detect(messageCall(fencedUserMessage(tc.text)...))
			if got.PatternID != tc.want {
				t.Fatalf("pattern ID = %q, want %q", got.PatternID, tc.want)
			}
		})
	}
}

// TestDetect_TerminalUserFenceAcrossParts proves the fence state follows the
// message: a fence opened in one text part hides a signature in the next one.
func TestDetect_TerminalUserFenceAcrossParts(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	call := messageCall(aipapi.Message{
		Role: aipapi.RoleUser,
		Parts: []aipapi.Part{
			{Kind: aipapi.PartText, Text: "Here is the tool output:\n```\n"},
			{Kind: aipapi.PartText, Text: failureText + "\n```\n"},
		},
	})
	if got := detector.Detect(call); got.Triggered() {
		t.Fatalf("pattern ID = %q, want no trigger from fenced code across parts", got.PatternID)
	}
}

// TestDetect_ItemAuthorityTerminalUserFence proves the same rule under item
// authority.
func TestDetect_ItemAuthorityTerminalUserFence(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	fenced := aipapi.Call{Items: []aipapi.Item{itemText(aipapi.RoleUser, "Tool output:\n```\n"+failureText+"\n```\n")}}
	if got := detector.Detect(fenced); got.Triggered() {
		t.Fatalf("pattern ID = %q, want no trigger from fenced user code", got.PatternID)
	}
	prose := aipapi.Call{Items: []aipapi.Item{itemText(aipapi.RoleUser, "Tool output: "+failureText)}}
	if got := detector.Detect(prose); got.PatternID != SignatureOpenCodeApplyPatchVerify {
		t.Fatalf("pattern ID = %q, want %q for unfenced user prose", got.PatternID, SignatureOpenCodeApplyPatchVerify)
	}
}

// TestDetect_ToolResultFenceIsRead proves fences are NOT stripped from tool
// results: tool output is the feedback channel, and a harness that wrapped its
// output in a fence would otherwise lose every detection without any signal.
func TestDetect_ToolResultFenceIsRead(t *testing.T) {
	t.Parallel()
	detector := mustDetector(t, DefaultLimits())
	fenced := "```\n" + failureText + "\n```\n"
	messageAuthority := messageCall(toolCallMessage("c1", "edit"), toolMessage("c1", "edit", fenced))
	if got := detector.Detect(messageAuthority); got.PatternID != SignatureOpenCodeApplyPatchVerify {
		t.Fatalf("message authority pattern ID = %q, want %q", got.PatternID, SignatureOpenCodeApplyPatchVerify)
	}
	itemAuthority := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "edit"}},
		itemToolResult("c1", "edit", fenced),
	}}
	if got := detector.Detect(itemAuthority); got.PatternID != SignatureOpenCodeApplyPatchVerify {
		t.Fatalf("item authority pattern ID = %q, want %q", got.PatternID, SignatureOpenCodeApplyPatchVerify)
	}
}
