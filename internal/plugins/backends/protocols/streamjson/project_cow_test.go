package streamjson

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func sameBacking[T any](a, b []T) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	return &a[0] == &b[0]
}

// TestProjectCOW_UntouchedItemsShared: at 172-item scale only the mutated
// item's Content container is cloned; untouched items share their Content
// backing with the caller's call, while the Items header itself is owned by
// the projection (downstream renumbering writes Item struct fields).
func TestProjectCOW_UntouchedItemsShared(t *testing.T) {
	small := strings.Repeat("ordinary history text ", 8)
	big := strings.Repeat("x", 8<<10)
	call := projectScaleCall(t, small, big, 1)

	projected, fragments, err := Project(t.Context(), call, ChatToolResult)
	if err != nil {
		t.Fatal(err)
	}
	if len(fragments.slots) != 1 {
		t.Fatalf("slots = %d, want 1", len(fragments.slots))
	}
	if sameBacking(projected.Items, call.Items) {
		t.Fatal("projected Items header must be cloned")
	}
	last := len(call.Items) - 1
	for i := range call.Items {
		wantShared := i != last
		if shared := sameBacking(projected.Items[i].Content, call.Items[i].Content); shared != wantShared {
			t.Fatalf("item %d Content shared=%v, want %v", i, shared, wantShared)
		}
		if call.Items[i].Content[0].Text == projected.Items[i].Content[0].Text && i == last {
			t.Fatal("slottable item must be replaced by a marker in the projection only")
		}
	}
	if got := call.Items[last].Content[0].Text; got != big {
		t.Fatal("Project mutated the caller's slottable text")
	}
	for i := 0; i < last; i++ {
		if call.Items[i].Content[0].Text != small {
			t.Fatalf("Project mutated untouched item %d", i)
		}
	}
}

func TestProjectCOW_InstructionsPartsSharedUntilWritten(t *testing.T) {
	big := strings.Repeat("y", 8<<10)
	call := aipapi.Call{Instructions: []aipapi.Message{
		{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "short instruction"}}},
		{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: big}}},
	}}

	projected, fragments, err := Project(t.Context(), call, ChatToolResult)
	if err != nil {
		t.Fatal(err)
	}
	if len(fragments.slots) != 1 {
		t.Fatalf("slots = %d, want 1", len(fragments.slots))
	}
	if sameBacking(projected.Instructions, call.Instructions) {
		t.Fatal("projected Instructions header must be cloned")
	}
	if !sameBacking(projected.Instructions[0].Parts, call.Instructions[0].Parts) {
		t.Fatal("untouched instruction Parts must stay shared")
	}
	if sameBacking(projected.Instructions[1].Parts, call.Instructions[1].Parts) {
		t.Fatal("mutated instruction Parts must be cloned")
	}
	if call.Instructions[1].Parts[0].Text != big {
		t.Fatal("Project mutated the caller's instruction text")
	}
	if projected.Instructions[1].Parts[0].Text == big {
		t.Fatal("projected instruction text must be a marker")
	}
}

func TestProjectCOW_ToolResultContainersClonedIndependently(t *testing.T) {
	big := strings.Repeat("z", 8<<10)
	t.Run("output slotted clones struct but shares parts", func(t *testing.T) {
		call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
			CallID: "c1", Name: "fn", Output: big,
			Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "small part"}},
		}}}}
		projected, fragments, err := Project(t.Context(), call, ChatToolResult)
		if err != nil {
			t.Fatal(err)
		}
		if !fragments.Present() {
			t.Fatal("expected inline Output slot")
		}
		got, want := projected.Items[0].ToolResult, call.Items[0].ToolResult
		if got == want {
			t.Fatal("ToolResult struct must be cloned when Output is written")
		}
		if !sameBacking(got.Parts, want.Parts) {
			t.Fatal("untouched ToolResult.Parts must stay shared when only Output is written")
		}
		if want.Output != big || want.Parts[0].Text != "small part" {
			t.Fatal("Project mutated the caller's ToolResultItem")
		}
	})
	t.Run("part slotted clones parts and struct", func(t *testing.T) {
		call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
			CallID: "c1", Name: "fn", Output: "small output",
			Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: big}},
		}}}}
		projected, fragments, err := Project(t.Context(), call, ChatToolResult)
		if err != nil {
			t.Fatal(err)
		}
		if !fragments.Present() {
			t.Fatal("expected slot for ToolResult part text")
		}
		got, want := projected.Items[0].ToolResult, call.Items[0].ToolResult
		if got == want {
			t.Fatal("ToolResult struct must be cloned before its Parts are written")
		}
		if sameBacking(got.Parts, want.Parts) {
			t.Fatal("mutated ToolResult.Parts must be cloned")
		}
		if want.Parts[0].Text != big || want.Output != "small output" {
			t.Fatal("Project mutated the caller's ToolResultItem parts")
		}
	})
	t.Run("gemini blobs are not written and stay shared", func(t *testing.T) {
		outputBlob := spillBlobForProject(t, `{"result":1}`)
		customBlob := spillBlobForProject(t, `[1,2]`)
		call := aipapi.Call{Items: []aipapi.Item{
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "fn", OutputBlob: outputBlob}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c2", Name: "fn", CustomOutputBlob: customBlob}},
		}}
		projected, fragments, err := Project(t.Context(), call, GeminiToolResult)
		if err != nil {
			t.Fatal(err)
		}
		if fragments.Present() {
			t.Fatal("Gemini tool-result blobs must not slot")
		}
		// hasFragments is true for these blobs, but no visit writes, so
		// nothing beyond the Items header is cloned and the blob handles
		// stay shared exactly as CloneCall shared them.
		if projected.Items[0].ToolResult != call.Items[0].ToolResult || projected.Items[0].ToolResult.OutputBlob != outputBlob {
			t.Fatal("untouched Gemini OutputBlob result must stay shared")
		}
		if projected.Items[1].ToolResult != call.Items[1].ToolResult || projected.Items[1].ToolResult.CustomOutputBlob != customBlob {
			t.Fatal("untouched Gemini CustomOutputBlob result must stay shared")
		}
	})
}

func TestProjectCOW_GeminiContentBlobPartNotCloned(t *testing.T) {
	blob := spillBlobForProject(t, `{"result":1}`)
	call := aipapi.Call{Instructions: []aipapi.Message{
		{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "c1", ContentBlob: blob}}},
	}}
	projected, fragments, err := Project(t.Context(), call, GeminiToolResult)
	if err != nil {
		t.Fatal(err)
	}
	if fragments.Present() {
		t.Fatal("Gemini legacy ContentBlob must not slot")
	}
	if !sameBacking(projected.Instructions[0].Parts, call.Instructions[0].Parts) {
		t.Fatal("a part the Gemini branch returns without writing must not force a clone")
	}
	if projected.Instructions[0].Parts[0].ContentBlob != blob || call.Instructions[0].Parts[0].ContentBlob != blob {
		t.Fatal("blob handle must stay shared and intact")
	}
}

func TestProjectCOW_ErrorLeavesOriginalUntouched(t *testing.T) {
	big := strings.Repeat("x", 8<<10)
	blob := spillBlobForProject(t, "payload")
	cases := map[string]func(call *aipapi.Call){
		"ordered text plus blob": func(call *aipapi.Call) {
			call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindMessage, Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "stale", TextBlob: blob},
			}})
		},
		"tool result output plus blob": func(call *aipapi.Call) {
			call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
				CallID: "c1", Name: "fn", Output: "stale", OutputBlob: blob,
			}})
		},
		"legacy text plus blob": func(call *aipapi.Call) {
			call.Instructions = append(call.Instructions, aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{
				{Kind: aipapi.PartText, Text: "stale", TextBlob: blob},
			}})
		},
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: big},
			}}}}
			spoil(&call)
			_, _, err := Project(t.Context(), call, ChatToolResult)
			if err == nil {
				t.Fatal("expected projection error")
			}
			if call.Items[0].Content[0].Text != big {
				t.Fatal("a write before the error leaked into the caller's call")
			}
			if len(call.Items) > 1 {
				switch {
				case call.Items[1].ToolResult != nil:
					tr := call.Items[1].ToolResult
					if tr.Output != "stale" || tr.OutputBlob != blob {
						t.Fatalf("error path mutated caller's ToolResultItem: %+v", tr)
					}
				case len(call.Items[1].Content) > 0:
					cp := call.Items[1].Content[0]
					if cp.Text != "stale" || cp.TextBlob != blob {
						t.Fatalf("error path mutated caller's content part: %+v", cp)
					}
				}
			}
			if len(call.Instructions) > 0 {
				p := call.Instructions[len(call.Instructions)-1].Parts[0]
				if p.Text != "stale" || p.TextBlob != blob {
					t.Fatalf("error path mutated caller's legacy part: %+v", p)
				}
			}
		})
	}
}

func TestProjectCOW_BlankSlotClonesContainer(t *testing.T) {
	blank := strings.Repeat(" \t\n", 4<<10)
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Content: []aipapi.ContentPart{
		{Kind: aipapi.ContentPartText, Text: blank},
	}}}}
	projected, fragments, err := Project(t.Context(), call, ChatToolResult)
	if err != nil {
		t.Fatal(err)
	}
	if !fragments.Present() {
		t.Fatal("expected blank slot")
	}
	if sameBacking(projected.Items[0].Content, call.Items[0].Content) {
		t.Fatal("blank-slot write must clone the container")
	}
	if call.Items[0].Content[0].Text != blank {
		t.Fatal("Project mutated the caller's blank text")
	}
	if strings.TrimSpace(projected.Items[0].Content[0].Text) != "" {
		t.Fatal("blank marker must itself be whitespace")
	}
}
