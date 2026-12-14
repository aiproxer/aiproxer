package acp

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestBuildPromptParams_includesMessageID(t *testing.T) {
	t.Parallel()
	p := buildPromptParams("sid", []map[string]any{{"type": "text", "text": "a"}}, "mid-1")
	if p["messageId"] != "mid-1" {
		t.Fatalf("%#v", p)
	}
}

func TestMessageIDForCall_fromExtension(t *testing.T) {
	t.Parallel()
	raw, _ := json.Marshal("fixed-id")
	call := aipapi.Call{
		ID:         "x",
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		Extensions: map[string]json.RawMessage{extMessageIDJSONKey: raw},
	}
	if messageIDForCall(&call) != "fixed-id" {
		t.Fatal(messageIDForCall(&call))
	}
}

func TestMessageIDForCall_fallbackIsDeterministic(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
	want := "msg_" + stableCallToken(&call)
	if got := messageIDForCall(&call); got != want {
		t.Fatalf("messageIDForCall() = %q, want %q", got, want)
	}
}

func TestMessageIDForCall_UsesAtMostOneFallbackToken(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   json.RawMessage
		want  string
		calls int
	}{
		{"missing", nil, "msg_token", 1},
		{"explicit", json.RawMessage(`" id "`), "id", 0},
		{"blank", json.RawMessage(`" "`), "msg_token", 1},
		{"invalid", json.RawMessage(`42`), "msg_token", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := &aipapi.Call{Extensions: map[string]json.RawMessage{extMessageIDJSONKey: tc.raw}}
			calls := 0
			got := messageIDForCallWithToken(call, func(got *aipapi.Call) string {
				calls++
				if got != call {
					t.Fatal("wrong call")
				}
				return "token"
			})
			if got != tc.want || calls != tc.calls {
				t.Fatalf("id=%q token calls=%d; want %q and %d", got, calls, tc.want, tc.calls)
			}
		})
	}
}
