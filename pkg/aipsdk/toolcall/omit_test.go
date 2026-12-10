package toolcall_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
)

func TestActionValuesPreserved(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		got  toolcall.Action
		want toolcall.Action
	}{
		{name: "unspecified", got: toolcall.ActionUnspecified, want: 0},
		{name: "pass", got: toolcall.ActionPass, want: 1},
		{name: "rewrite", got: toolcall.ActionRewrite, want: 2},
		{name: "reject", got: toolcall.ActionReject, want: 3},
		{name: "steer", got: toolcall.ActionSteer, want: 4},
		{name: "omit allocates immediately after steer", got: toolcall.ActionOmit, want: toolcall.ActionSteer + 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.got != tc.want {
				t.Fatalf("action = %d, want %d", tc.got, tc.want)
			}
		})
	}
}

// An omission carries only ReasonCode/Decision evidence: it is never a usable
// steer, and attaching a steer payload, rewritten name, or rewritten arguments
// does not make it one. The assembler (not this package) rejects a malformed
// or unsupported explicit omission fail-closed.
func TestResult_OmitNeverUsableSteer(t *testing.T) {
	t.Parallel()
	validSteer := &toolcall.SteerRequest{Instruction: "call an offered tool", TurnBudget: 1}
	cases := []struct {
		name string
		res  toolcall.Result
	}{
		{
			name: "bare omission with denial evidence",
			res: toolcall.Result{
				Action:     toolcall.ActionOmit,
				ReasonCode: toolcall.ReasonUnrepairable,
				Decision:   &toolcall.ValidationEvidence{ReasonCode: toolcall.ReasonUnrepairable},
			},
		},
		{
			name: "omission carrying a steer payload",
			res:  toolcall.Result{Action: toolcall.ActionOmit, Steer: validSteer},
		},
		{
			name: "omission carrying a rewritten tool name",
			res:  toolcall.Result{Action: toolcall.ActionOmit, ToolName: "offered_tool"},
		},
		{
			name: "omission carrying rewritten arguments",
			res:  toolcall.Result{Action: toolcall.ActionOmit, ArgsJSON: []byte(`{}`)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, ok := tc.res.UsableSteer(); ok || got != nil {
				t.Fatalf("UsableSteer() = (%v, %v), want (nil, false)", got, ok)
			}
		})
	}
}
