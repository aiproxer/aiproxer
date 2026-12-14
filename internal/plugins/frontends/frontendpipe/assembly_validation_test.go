package frontendpipe_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestAssemblyRestoresResultBeforeHook(t *testing.T) {
	payload := strings.Repeat("result", spill.Threshold/6+1)
	exec := &hookExec{}
	spec := testSpec(exec, &hookWire{})
	spec.SpillFields = frontendpipe.FragmentPaths([][]string{{"output"}}, nil)
	decodes, releases, hooks := 0, 0, 0
	spec.Decode = func(d frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
		decodes++
		if len(d.Body) > 512 {
			t.Fatal("restoration fell back to the full wire body")
		}
		var input struct{ Output string }
		if err := json.Unmarshal(d.Body, &input); err != nil {
			return nil, err
		}
		return &frontendpipe.Decoded{Call: &aipapi.Call{
			PreviousResponseID: "parent",
			Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
				CallID: "call-1", Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: input.Output}},
			}}},
		}}, nil
	}
	spec.AfterDecode = func(_ context.Context, d *frontendpipe.Decoded) error {
		hooks++
		if d.Call.Session.AuthoritativeSessionID != "session" || d.Call.Session.ResumeToken != "resume" {
			t.Fatalf("authoritative session not applied before assembly: %+v", d.Call.Session)
		}
		p := d.Call.Items[0].ToolResult.Parts[0]
		if p.TextBlob == nil {
			t.Fatal("assembly hook did not receive restored result blob")
		}
		r, err := p.OpenText()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil || string(b) != payload {
			t.Fatal("restored result changed")
		}
		d.Call.Items = append([]aipapi.Item{{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{
			CallID: "call-1", Name: "lookup",
		}}}, d.Call.Items...)
		return nil
	}
	spec.ReleaseDecoded = func(context.Context, *frontendpipe.Decoded) { releases++ }
	body, err := json.Marshal(map[string]string{"output": payload})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(frontendpipe.WithCanonicalSpillLedger(t.Context(), spill.NewLedger()), http.MethodPost, "/v1/x", strings.NewReader(string(body)))
	req.Header.Set("X-AIP-Session-ID", "session")
	req.Header.Set("X-AIP-Resume-Token", "resume")
	rec := httptest.NewRecorder()
	frontendpipe.ServeHTTP(&spec, rec, req)
	if rec.Code != http.StatusOK || !exec.called || decodes != 1 || hooks != 1 || releases != 1 {
		t.Fatalf("status=%d executed=%t decodes/hooks/releases=%d/%d/%d body=%s", rec.Code, exec.called, decodes, hooks, releases, rec.Body)
	}
}

func TestAssemblyReleaseOnRestorationFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(frontendpipe.WithCanonicalSpillLedger(t.Context(), spill.NewLedger()))
	defer cancel()
	exec := &hookExec{}
	spec := testSpec(exec, &hookWire{})
	spec.SpillFields = frontendpipe.FragmentPaths([][]string{{"input"}}, nil)
	decodes, releases := 0, 0
	spec.Decode = func(d frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
		decodes++
		if len(d.Body) > 512 {
			t.Fatal("expected compact decode")
		}
		var input struct{ Input string }
		if err := json.Unmarshal(d.Body, &input); err != nil {
			return nil, err
		}
		call := validCall()
		call.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: input.Input}
		cancel()
		return &frontendpipe.Decoded{Call: call}, nil
	}
	spec.AfterDecode = func(context.Context, *frontendpipe.Decoded) error {
		t.Fatal("assembly after restoration failed")
		return nil
	}
	spec.ReleaseDecoded = func(context.Context, *frontendpipe.Decoded) { releases++ }
	body := `{"input":"` + strings.Repeat("x", spill.Threshold+1) + `"}`
	rec := httptest.NewRecorder()
	frontendpipe.ServeHTTP(&spec, rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/x", strings.NewReader(body)))
	if rec.Code != http.StatusServiceUnavailable || exec.called || decodes != 1 || releases != 1 {
		t.Fatalf("status=%d executed=%t decodes/releases=%d/%d", rec.Code, exec.called, decodes, releases)
	}
}

func TestAssemblyWithoutHookRejectsOrphan(t *testing.T) {
	exec := &hookExec{}
	spec := testSpec(exec, &hookWire{})
	releases := 0
	spec.ReleaseDecoded = func(context.Context, *frontendpipe.Decoded) { releases++ }
	spec.Decode = func(frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
		return &frontendpipe.Decoded{Call: &aipapi.Call{PreviousResponseID: "parent", Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c", Output: "value"}}}}}, nil
	}
	rec := httptest.NewRecorder()
	frontendpipe.ServeHTTP(&spec, rec, httptest.NewRequest(http.MethodPost, "/v1/x", strings.NewReader("{}")))
	if rec.Code != http.StatusBadRequest || exec.called || releases != 1 {
		t.Fatalf("status=%d executed=%t releases=%d", rec.Code, exec.called, releases)
	}
}

func TestAssemblyReleaseDecodedOnFailure(t *testing.T) {
	for _, failure := range []string{"decode", "local validation", "hook", "full validation", "nil call", "nil decoded"} {
		t.Run(failure, func(t *testing.T) {
			exec := &hookExec{}
			spec := testSpec(exec, &hookWire{})
			releases := 0
			spec.ReleaseDecoded = func(context.Context, *frontendpipe.Decoded) { releases++ }
			spec.Decode = func(frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
				d := &frontendpipe.Decoded{Call: validCall()}
				switch failure {
				case "decode":
					return d, errors.New("decode rejected after allocation")
				case "local validation":
					d.Call.Items[0].Content = nil
				case "nil call":
					d.Call = nil
				case "nil decoded":
					return nil, nil
				}
				return d, nil
			}
			spec.AfterDecode = func(_ context.Context, d *frontendpipe.Decoded) error {
				if failure == "hook" {
					return errors.New("parent not found")
				}
				if failure == "full validation" {
					d.Call = &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
						CallID: "missing", Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "output"}},
					}}}}
				}
				return nil
			}
			rec := httptest.NewRecorder()
			frontendpipe.ServeHTTP(&spec, rec, httptest.NewRequest(http.MethodPost, "/v1/x", strings.NewReader("{}")))
			want := 1
			if failure == "nil decoded" {
				want = 0
			}
			if rec.Code != http.StatusBadRequest || exec.called || releases != want {
				t.Fatalf("status=%d executed=%t releases=%d want=%d", rec.Code, exec.called, releases, want)
			}
		})
	}
}

// A fresh call that fails the orphan rule is refused before the hook runs, so
// hook owners may rely on fully valid input; only a parent-referencing suffix
// defers its orphan check to the hook that assembles the parent.
func TestAssemblyRejectsFreshOrphanBeforeHook(t *testing.T) {
	exec := &hookExec{}
	spec := testSpec(exec, &hookWire{})
	hooks, releases := 0, 0
	spec.Decode = func(frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
		return &frontendpipe.Decoded{Call: &aipapi.Call{Items: []aipapi.Item{{
			Kind:       aipapi.ItemKindToolResult,
			ToolResult: &aipapi.ToolResultItem{CallID: "orphan", Output: "value"},
		}}}}, nil
	}
	spec.AfterDecode = func(context.Context, *frontendpipe.Decoded) error {
		hooks++
		return nil
	}
	spec.ReleaseDecoded = func(context.Context, *frontendpipe.Decoded) { releases++ }
	rec := httptest.NewRecorder()
	frontendpipe.ServeHTTP(&spec, rec, httptest.NewRequest(http.MethodPost, "/v1/x", strings.NewReader("{}")))
	if rec.Code != http.StatusBadRequest || hooks != 0 || exec.called || releases != 1 {
		t.Fatalf("status=%d hooks=%d executed=%t releases=%d", rec.Code, hooks, exec.called, releases)
	}
}
