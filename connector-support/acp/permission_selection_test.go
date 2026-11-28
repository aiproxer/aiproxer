package acp

import (
	"encoding/json"
	"testing"
)

func TestAutoApprovePermissionRequest_SelectsOnlyAnUnambiguousOneTimeApproval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, params, want string
	}{
		{"unique", `{"options":[{"optionId":"always","kind":"allow_always"},{"optionId":"once","kind":"allow_once"}]}`, "once"},
		{"ambiguous", `{"options":[{"optionId":"a","kind":"allow_once"},{"optionId":"b","kind":"allow_once"}]}`, ""},
		{"persistent only", `{"options":[{"optionId":"always","kind":"allow_always"}]}`, ""},
		{"malformed", `{"options":"nope"}`, ""},
	} {
		outcome, _ := AutoApprovePermissionRequest(json.RawMessage(tc.params)).(map[string]any)["outcome"].(map[string]any)
		if tc.want == "" {
			if outcome["outcome"] != "cancelled" {
				t.Errorf("%s: outcome = %v, want cancelled", tc.name, outcome)
			}
			continue
		}
		if outcome["outcome"] != "selected" || outcome["optionId"] != tc.want {
			t.Errorf("%s: outcome = %v, want %q", tc.name, outcome, tc.want)
		}
	}
}
