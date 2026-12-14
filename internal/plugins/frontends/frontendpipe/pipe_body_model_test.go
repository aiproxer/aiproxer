package frontendpipe_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
)

// TestIngressBodyModelRoute_UsesScannedModel keeps the standard ingress route
// decision observable at the decode boundary: the selector must come from the
// exact top-level model member, including escaped member names and values,
// duplicate last-wins, and the default route for null/non-string/absent.
func TestIngressBodyModelRoute_UsesScannedModel(t *testing.T) {
	t.Parallel()
	if (frontendpipe.DecodeContext{}).BodyWasValidated() {
		t.Fatal("direct decode context manufactured validation evidence")
	}
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{name: "plain", body: `{"model":"stub:body-model"}`, want: "stub:body-model"},
		{name: "escaped member", body: `{"m\u006fdel":"stub:body-model"}`, want: "stub:body-model"},
		{name: "escaped value", body: `{"model":"stub\u003abody-model"}`, want: "stub:body-model"},
		{name: "nested ignored", body: `{"outer":{"model":"stub:nested"},"model":"stub:body-model"}`, want: "stub:body-model"},
		{name: "duplicate last wins", body: `{"model":"stub:first","model":"stub:body-model"}`, want: "stub:body-model"},
		{name: "null", body: `{"model":null}`, want: "stub:default"},
		{name: "non-string", body: `{"model":42}`, want: "stub:default"},
		{name: "absent", body: `{"input":"x"}`, want: "stub:default"},
		{name: "unknown prefix", body: `{"model":"other:model"}`, want: "stub:default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			log := &orderingLog{}
			spec := newOrderingSpec(log, &orderingExec{log: log}, &orderingAdmission{log: log}, &orderingObserver{log: log})
			decode := spec.Decode
			spec.Decode = func(dctx frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
				if !dctx.BodyWasValidated() {
					t.Fatal("buffered decode lost completed preflight evidence")
				}
				return decode(dctx)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/create", strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			frontendpipe.ServeHTTP(&spec, rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
			}
			if indexOf(log.snapshot(), "decode:"+tc.want) < 0 {
				t.Fatalf("decode route = %q, want decode:%s", log.snapshot(), tc.want)
			}
		})
	}
}

// TestIngressBodyModelRoute_SurvivesSpillAndCompaction proves the capture path
// keeps the model route decision exact without a second full-body decode: the
// request is spilled, the body handed to the protocol decode is a compacted
// rewrite, and the recorded model span still selects the route before that
// rewrite replaces its content.
func TestIngressBodyModelRoute_SurvivesSpillAndCompaction(t *testing.T) {
	t.Parallel()
	ledger := spill.NewLedger()
	big := strings.Repeat("x", 2*spill.Threshold)
	body := `{"model":"stub:body-model","messages":[{"role":"user","content":"` + big + `"}]}`

	log := &orderingLog{}
	spec := newOrderingSpec(log, &orderingExec{log: log}, &orderingAdmission{log: log}, &orderingObserver{log: log})
	spec.MaxRequestBodyBytes = int64(len(body)) + 1
	// A captured-tap pipeline would keep the verbatim body; the compacted
	// rewrite is the path under test, so publish no traffic ports.
	spec.TrafficPorts = traffic.PortBundle{}
	spec.SpillFields = frontendpipe.FragmentPaths([][]string{{"messages", "content"}}, nil)
	var compacted bool
	spec.Decode = func(dctx frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
		if dctx.BodyWasValidated() {
			t.Fatal("rewritten capture claimed unchanged-body preflight evidence")
		}
		log.add("decode:" + dctx.RouteSelector)
		var wire struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(dctx.Body, &wire); err != nil || len(wire.Messages) == 0 {
			return nil, err
		}
		// Mirror a protocol codec: the wire text reaches the canonical call
		// verbatim, fragment tokens included.
		compacted = compacted || bytes.Contains([]byte(wire.Messages[0].Content), []byte("aipfragment_"))
		call := orderingValidCall()
		call.Items[0].Content = []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: wire.Messages[0].Content}}
		return &frontendpipe.Decoded{Call: call, RouteSelector: dctx.RouteSelector}, nil
	}

	ctx := frontendpipe.WithCanonicalSpillLedger(t.Context(), ledger)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/create", strings.NewReader(body))
	rec := httptest.NewRecorder()
	frontendpipe.ServeHTTP(&spec, rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if !compacted {
		t.Fatal("decode received the verbatim body: the compacted capture path was not exercised")
	}
	if indexOf(log.snapshot(), "decode:stub:body-model") < 0 {
		t.Fatalf("decode route = %q, want decode:stub:body-model", log.snapshot())
	}
}
