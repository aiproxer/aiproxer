package rewrite_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	call := &aipapi.Call{Items: []aipapi.Item{itemToolCall(`{"file_path":"` + fixtureTarget + `"}`)}}
	r := fixtureRewriter(t)
	out, _, err := r.RewriteCall(call)
	if err != nil || out == call || !strings.Contains(out.Items[0].ToolCall.Arguments, fixtureVPath) {
		t.Fatalf("ordered history missed: %+v %v", out, err)
	}
}
