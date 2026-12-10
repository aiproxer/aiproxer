package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	coremet "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/internal/infra/tokenizers/tiktoken"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

type accountingTransitionSubmit struct {
	ordered bool
	blob    *aipapi.ContentBlob
}

func (accountingTransitionSubmit) ID() string                        { return "accounting-transition" }
func (accountingTransitionSubmit) Order() int                        { return 0 }
func (accountingTransitionSubmit) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }
func (accountingTransitionSubmit) AcceptsContentBlobs() bool         { return true }
func (h accountingTransitionSubmit) Handle(_ context.Context, call *aipapi.Call, _ *sdkhooks.SubmitMeta) (sdkhooks.SubmitDecision, error) {
	if h.blob != nil {
		call.Instructions[0].Parts[0] = aipapi.Part{Kind: aipapi.PartText, TextBlob: h.blob}
	}
	instructions := call.Instructions
	conversation := *call
	conversation.Instructions = nil
	caps := aipapi.NewBackendCaps()
	if h.ordered {
		caps = aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems)
	}
	target := aipapi.DefaultLegacyProjectionTarget(caps, aipapi.ReasoningReplaySupport{})
	out, err := aipapi.AdaptCallForCandidate(conversation, target)
	if err != nil {
		return sdkhooks.SubmitDecision{}, err
	}
	out.Instructions = instructions
	*call = out
	return sdkhooks.SubmitDecision{}, nil
}

type accountingTransitionTransport func(*http.Request) (*http.Response, error)

func (f accountingTransitionTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// Wire corpus uses the existing Anthropic Messages shapes:
// https://platform.claude.com/docs/en/api/messages/create
// Raw Chat string/null tool content is also pinned by the raw-result-type-presence spec.
func TestAccountingTransition_DecodeFreezeAndDispatch(t *testing.T) {
	wireBodies := map[string][]byte{}
	var frontendSourceKey string
	for _, frontend := range []string{"anthropic", "chat", "canonical-null"} {
		for _, ordered := range []bool{false, true} {
			for _, mutate := range []bool{false, true} {
				t.Run(frontend+"/"+map[bool]string{false: "legacy", true: "ordered"}[ordered]+"/"+map[bool]string{false: "narrow", true: "changed"}[mutate], func(t *testing.T) {
					if frontend == "anthropic" && !ordered {
						t.Skip("anthropic frontend emits ordered items")
					}
					producer := frontend
					if frontend == "canonical-null" {
						producer = "chat"
					}
					data, err := os.ReadFile("testdata/cache-accounting-" + producer + ".json")
					if err != nil {
						t.Fatal(err)
					}
					var fixture struct {
						Call       aipapi.Call
						Invocation aipapi.Invocation
					}
					if err := json.Unmarshal(data, &fixture); err != nil {
						t.Fatal(err)
					}
					call := &fixture.Call
					call.Invocation = fixture.Invocation
					// Raw null is an existing canonical input, not valid Chat null ingress.
					if frontend == "canonical-null" {
						if call.HasItemAuthority() {
							call.Items[len(call.Items)-1].ToolResult.Output = "null"
						} else {
							call.Messages[3].Parts[0].Content = json.RawMessage("null")
						}
					}
					call.ID = "accounting-transition"
					if err := call.Validate(); err != nil {
						t.Fatal(err)
					}
					counter, err := tiktoken.NewCounter(tiktoken.Config{DefaultEncoding: "cl100k_base", ModelMappings: map[string]string{"claude-sonnet-4-6": "cl100k_base"}})
					if err != nil {
						t.Fatal(err)
					}
					legacyCount, err := counter.CountCall(t.Context(), accountingapp.CountCallInput{Model: "claude-sonnet-4-6", Call: *call})
					sourceCountKnown := frontend == "anthropic" || call.HasItemAuthority()
					if sourceCountKnown && err != nil {
						t.Fatal(err)
					}
					if !sourceCountKnown && !errors.Is(err, accountingapp.ErrLocalUnavailable) {
						t.Fatalf("legacy tool-result estimate must remain explicitly unavailable: %v", err)
					}
					wantBytes, wantTokens := int64(32), 35
					if frontend == "anthropic" {
						wantBytes, wantTokens = 16, 14
					}
					if frontend == "canonical-null" {
						wantBytes, wantTokens = 30, 33
					}
					summary := coremet.PreparedInputSummaryFromCall(*call)
					if summary.TextBytes != wantBytes || !summary.TextBytesPresent || !summary.TextTokensEstimated || summary.MethodRef != "local.boundary.canonical.v1" {
						t.Fatalf("summary quality: %+v", summary)
					}
					ex := TestExecutor()
					ex.Store, err = b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
					if err != nil {
						t.Fatal(err)
					}
					var blob *aipapi.ContentBlob
					if frontend == "anthropic" {
						blob, _ = blobfixture.New(t, "be brief")
					}
					ex.Bus = hooks.New(hooks.Config{SubmitHooks: []sdkhooks.SubmitHook{accountingTransitionSubmit{ordered: ordered, blob: blob}}})
					holder := &checkpoint.RequestHolder{}
					rec := &recordingMeter{}
					ex.MeteringRecorder = rec
					ex.AdminCountService = accountingapp.NewService(accountingapp.ServiceConfig{Mode: accountingapp.ModeLocalOnly}, nil, counter)
					frozenCounts := 0
					ex.Preflight = accountingpreflight.NewChecker(authorityAdmissionCountFunc(func(ctx context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
						got, err := counter.CountCall(ctx, in)
						if len(holder.BackendIngress) > 0 {
							frozenCounts++
							if err := in.Call.Validate(); err != nil {
								t.Error(err)
							}
							if in.Call.HasItemAuthority() != ordered {
								t.Error("wrong counted authority")
							}
							if frontend == "anthropic" && (len(in.Call.Instructions) != 1 || in.Call.Instructions[0].Parts[0].TextBlob == nil) {
								t.Error("lost independent spilled envelope")
							}
							reference := aipapi.CloneCall(in.Call)
							if ordered {
								reference, err = aipapi.AdaptCallForCandidate(reference, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
								if err != nil {
									t.Fatal(err)
								}
							}
							reference, materializeErr := aipapi.MaterializeBlobs(reference)
							if materializeErr != nil {
								t.Fatal(materializeErr)
							}
							referenceFreeze, freezeErr := checkpoint.FreezeBillable(reference)
							if freezeErr != nil {
								t.Fatal(freezeErr)
							}
							for _, snap := range holder.BackendIngress {
								if snap.Billable.Version != 2 || (snap.Billable.Fingerprint == referenceFreeze.Fingerprint) == ordered {
									t.Error("freeze domains changed")
								}
								if bound, ok := checkpoint.QuantityComponentValue(snap.Public.Quantities, metering.ComponentOutputToken); !ok || bound != 32 {
									t.Errorf("frozen output bound=%d/%t", bound, ok)
								}
								if err := snap.Billable.AssertNotWidened(in.Call); err != nil {
									t.Error(err)
								}
							}
							countKnown := frontend == "anthropic" || ordered
							if countKnown {
								if err != nil || got.InputTokens != wantTokens || got.Accounting.Authority != aipapi.UsageAuthorityEstimated || got.Accounting.Source != aipapi.UsageSourceLocalTokenizer {
									t.Errorf("local count=%+v err=%v want=%d", got, err, wantTokens)
								}
							} else if !errors.Is(err, accountingapp.ErrLocalUnavailable) {
								t.Errorf("legacy tool history became countable: %v", err)
							}
							if gotSummary := coremet.PreparedInputSummaryFromCall(in.Call); gotSummary.TextBytes != wantBytes || gotSummary.TextTokens != summary.TextTokens || gotSummary.MethodRef != summary.MethodRef {
								t.Errorf("boundary domain drift: %+v", gotSummary)
							}
							if mutate {
								if len(in.Call.Instructions) > 0 {
									in.Call.Instructions[0].Parts[0] = aipapi.TextPart("changed")
								} else if ordered {
									in.Call.Items[0].Content[0].Text = "changed"
								} else {
									in.Call.Messages[0].Parts[0].Text = "changed"
								}
							} else {
								*in.Call.Options.MaxOutputTokens = 16
							}
						}
						return got, err
					}), accountingpreflight.Config{Enabled: true, Mode: accountingpreflight.ModeAdvisory})
					var bodies [][]byte
					client := &http.Client{Transport: accountingTransitionTransport(func(r *http.Request) (*http.Response, error) {
						defer func() { _ = r.Body.Close() }()
						body, err := io.ReadAll(r.Body)
						if err != nil {
							return nil, err
						}
						bodies = append(bodies, body)
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(accountingTransitionStream)), Request: r}, nil
					})}
					ex.Backends = map[string]execbackend.Backend{"anthropic": anthropicmessages.NewBackend(anthropicmessages.Config{BaseURL: "https://provider.invalid", APIKey: "test", HTTPClient: client, SDKMaxRetries: new(0)})}
					ctx := withMeteringHolder(execctx.WithDetachedSession(t.Context(), execctx.DetachedSession{}), holder)
					stream, err := ex.Execute(ctx, call)
					var collected aipapi.Collected
					if err == nil {
						collected, err = aipapi.Collect(ctx, stream)
					}
					if frozenCounts != 1 || holder.FrontendIngress == nil || len(holder.BackendIngress) != 1 {
						t.Fatalf("capture/freeze count=%d FE=%v BE=%d err=%v", frozenCounts, holder.FrontendIngress != nil, len(holder.BackendIngress), err)
					}
					if mutate {
						if !errors.Is(err, checkpoint.ErrUnmeasuredWidening) || len(bodies) != 0 {
							t.Fatalf("changed content err=%v sends=%d", err, len(bodies))
						}
					} else {
						if err != nil || len(bodies) != 1 {
							t.Fatalf("unchanged err=%v sends=%d", err, len(bodies))
						}
						if prior, ok := wireBodies[frontend]; ok && !bytes.Equal(prior, bodies[0]) {
							t.Fatalf("authority conversion changed provider body:\n%s\n%s", prior, bodies[0])
						}
						wireBodies[frontend] = append([]byte(nil), bodies[0]...)
						var wire struct {
							MaxTokens int `json:"max_tokens"`
							System    []struct{ Text string }
							Messages  []json.RawMessage
						}
						if err := json.Unmarshal(bodies[0], &wire); err != nil {
							t.Fatal(err)
						}
						wantMessages := 3
						if frontend == "anthropic" {
							wantMessages = 1
						}
						if wire.MaxTokens != 16 || len(wire.Messages) != wantMessages {
							t.Fatalf("provider shape: %s", bodies[0])
						}
						if frontend == "anthropic" && (len(wire.System) != 1 || wire.System[0].Text != "be brief") {
							t.Fatalf("provider envelope: %s", bodies[0])
						}
						if !collected.FinishReceived || collected.InputTokens != 100 || collected.OutputTokens != 1 || collected.Text.String() != "ok" {
							t.Fatalf("provider usage/terminal: input=%d output=%d finish=%t text=%q", collected.InputTokens, collected.OutputTokens, collected.FinishReceived, collected.Text.String())
						}
					}
					fe := holder.FrontendIngress.Public
					n, known := checkpoint.QuantityComponentValue(fe.Quantities, metering.ComponentInputToken)
					if known != sourceCountKnown || known && n != int64(legacyCount.InputTokens) {
						t.Fatalf("frontend quantity=%d/%t", n, known)
					}
					ingressFacts := 0
					for _, fact := range rec.Facts() {
						if fact.Boundary != metering.BoundaryFrontendIngress && fact.Boundary != metering.BoundaryBackendIngress {
							continue
						}
						ingressFacts++
						prefix, id := "fe-ingress:", fact.Correlation.RequestID
						if fact.Boundary == metering.BoundaryBackendIngress {
							prefix, id = "be-ingress:", fact.Correlation.BLegID
						}
						if fact.Boundary == metering.BoundaryFrontendIngress {
							if frontendSourceKey != "" && fact.SourceEventKey() != frontendSourceKey {
								t.Error("authority changed request source key")
							}
							frontendSourceKey = fact.SourceEventKey()
						} else {
							n, known := checkpoint.QuantityComponentValue(fact.Quantities, metering.ComponentInputToken)
							if known != (frontend == "anthropic" || ordered) || known && n != int64(wantTokens) {
								t.Errorf("backend quantity=%d/%t", n, known)
							}
						}
						if id == "" || fact.FactID != prefix+id || fact.SourceID != prefix+id || fact.SourceEventKey() == "" || fact.Authority != metering.AuthorityEstimated || fact.Source != metering.SourceObserved {
							t.Fatalf("fact identity/quality: %+v", fact)
						}
					}
					if ingressFacts != 2 {
						t.Fatalf("ingress facts=%d want FE and BE", ingressFacts)
					}
				})
			}
		}
	}
}

const accountingTransitionStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":100,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}

event: message_stop
data: {"type":"message_stop"}

`
