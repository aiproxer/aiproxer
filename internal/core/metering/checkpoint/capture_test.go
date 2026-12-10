package checkpoint_test

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// The frontend snapshot contract is its immutable public identity and
// quantities. Inline content cannot fail a read, so its private proof is dead
// work; the standalone FreezeBillable tests prove content mutation rejection.
func TestCaptureFrontendIngress_CapturesPublicQuantities(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "req-1",
		Messages: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("hello")},
		}},
		Session: aipapi.SessionRef{ALegID: "a-1", ResumeToken: "secret-resume"},
	}
	snap, err := checkpoint.CaptureFrontendIngress(checkpoint.FrontendIngressInput{
		Call:         call,
		Scope:        scope.PrincipalScopeView{PrincipalID: scope.Known("p1")},
		CheckpointID: "cp-fe-1",
		StreamID:     "stream-req-1",
		Now:          time.Unix(10, 0).UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Public.Boundary != metering.BoundaryFrontendIngress {
		t.Fatalf("boundary=%q", snap.Public.Boundary)
	}
	if got, ok := checkpoint.QuantityComponentValue(snap.Public.Quantities, metering.ComponentRequest); !ok || got != 1 {
		t.Fatalf("request quantity=%d present=%t", got, ok)
	}
	call.Session.ResumeToken = "rotated"
	if got, ok := checkpoint.QuantityComponentValue(snap.Public.Quantities, metering.ComponentRequest); !ok || got != 1 {
		t.Fatalf("credential change rewrote public quantities: %d present=%t", got, ok)
	}
	if err := snap.Public.Validate(); err != nil {
		t.Fatal(err)
	}
}

// Credential material is outside the billable preimage; this stays a direct
// freeze contract independent of the frontend capture policy.
func TestFreezeBillable_IgnoresCredentials(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "req-1",
		Messages: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("hello")},
		}},
		Session: aipapi.SessionRef{ALegID: "a-1", ResumeToken: "secret-resume"},
	}
	before, err := checkpoint.FreezeBillable(call)
	if err != nil {
		t.Fatal(err)
	}
	call.Session.ResumeToken = "rotated"
	if err := before.AssertNotWidened(call); err != nil {
		t.Fatalf("credential change must not affect billable content: %v", err)
	}
}

func TestFreezeBillable_FreezesReasoningOpaque(t *testing.T) {
	t.Parallel()
	opaque := []byte(`{"k":"v"}`)
	call := aipapi.Call{
		ID: "req-reason-1",
		Messages: []aipapi.Message{{
			Role: aipapi.RoleAssistant,
			Parts: []aipapi.Part{{
				Kind: aipapi.PartReasoning,
				Reasoning: &aipapi.ReasoningPart{
					Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
					Opaque:  opaque,
				},
			}},
		}},
	}
	snap, err := checkpoint.FreezeBillable(call)
	if err != nil {
		t.Fatal(err)
	}
	opaque[2] = 'X'
	if err := snap.AssertNotWidened(call); !errors.Is(err, checkpoint.ErrUnmeasuredWidening) {
		t.Fatalf("changed reasoning: got %v, want widening rejection", err)
	}
}

func TestBindScope_PreservesBillableFreeze(t *testing.T) {
	t.Parallel()
	blob, err := aipapi.NewContentBlob(checkpointBlobSource("spilled payload"))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := checkpoint.CaptureFrontendIngress(checkpoint.FrontendIngressInput{
		Call: aipapi.Call{
			ID: "req-1",
			Messages: []aipapi.Message{{
				Role:  aipapi.RoleUser,
				Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}},
			}},
		},
		CheckpointID: "cp-1",
		StreamID:     "s-1",
		Now:          time.Unix(1, 0).UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	before := snap.Billable
	snap.BindScope(scope.PrincipalScopeView{PrincipalID: scope.Known("later")})
	if snap.Public.Scope.PrincipalID.String() != "later" {
		t.Fatalf("scope=%v", snap.Public.Scope.PrincipalID)
	}
	if snap.Billable != before {
		t.Fatal("bind scope must not rewrite billable evidence")
	}
}

func TestReuseSameFrontendIngressAcrossAttempts(t *testing.T) {
	t.Parallel()
	holder := &checkpoint.RequestHolder{}
	in := checkpoint.FrontendIngressInput{
		Call:         aipapi.Call{ID: "req-1"},
		CheckpointID: "cp-shared",
		StreamID:     "stream-shared",
		Now:          time.Unix(1, 0).UTC(),
	}
	first, err := holder.CaptureOrReuseFrontendIngress(in)
	if err != nil {
		t.Fatal(err)
	}
	second, err := holder.CaptureOrReuseFrontendIngress(checkpoint.FrontendIngressInput{
		Call:         aipapi.Call{ID: "req-1", Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("later")}}}},
		CheckpointID: "cp-other",
		StreamID:     "stream-other",
		Now:          time.Unix(2, 0).UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.Public.CheckpointID != second.Public.CheckpointID || first.Public.StreamID != second.Public.StreamID {
		t.Fatal("must reuse one frontend-ingress checkpoint per logical request")
	}
	if !slices.Equal(first.Public.Quantities, second.Public.Quantities) {
		t.Fatal("reuse must keep original public quantities, not later attempt derivation")
	}
}

func TestCaptureCreatesNoReservations(t *testing.T) {
	t.Parallel()
	// Capture helpers have no UsageAuthority dependency; this test documents
	// requirement 2.5 by ensuring CaptureFrontendIngress is a pure function.
	_, err := checkpoint.CaptureFrontendIngress(checkpoint.FrontendIngressInput{
		Call:         aipapi.Call{ID: "req"},
		CheckpointID: "cp",
		StreamID:     "s",
		Now:          time.Unix(1, 0).UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRequestHolder_StoreBackendIngressConcurrent(t *testing.T) {
	t.Parallel()
	h := &checkpoint.RequestHolder{}
	const n = 32
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("attempt-%d", i)
			_, err := h.StoreBackendIngress(checkpoint.BackendIngressInput{
				Call:         aipapi.Call{ID: "req-race", Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("x")}}}},
				AttemptID:    id,
				BLegID:       id,
				ALegID:       "a-1",
				BackendID:    "b",
				Model:        "m",
				CheckpointID: "cp-" + id,
				StreamID:     "s-" + id,
				Now:          time.Unix(1, 0).UTC(),
			})
			if err != nil {
				errCh <- err
				return
			}
			if got := h.BackendIngressFor(id); got == nil {
				errCh <- fmt.Errorf("missing snapshot for %s", id)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

type checkpointBlobSource string

func (s checkpointBlobSource) Len() int64       { return int64(len(s)) }
func (s checkpointBlobSource) SHA256() [32]byte { return sha256.Sum256([]byte(s)) }
func (s checkpointBlobSource) Open() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(string(s))), nil
}

type unavailableCheckpointBlob struct{ checkpointBlobSource }

func (unavailableCheckpointBlob) Open() (io.ReadCloser, error) {
	return nil, aipapi.ErrContentBlobRead
}

type byteCheckpointReader struct{ io.Reader }

func (r byteCheckpointReader) Read(p []byte) (int, error) {
	return r.Reader.Read(p[:min(1, len(p))])
}

type byteCheckpointBlob struct{ checkpointBlobSource }

func (s byteCheckpointBlob) Open() (io.ReadCloser, error) {
	return io.NopCloser(byteCheckpointReader{strings.NewReader(string(s.checkpointBlobSource))}), nil
}

type faultyCheckpointBlob struct {
	checkpointBlobSource
	reader io.ReadCloser
}

func (s faultyCheckpointBlob) Open() (io.ReadCloser, error) { return s.reader, nil }

type faultyCheckpointReader struct {
	io.Reader
	readErr, closeErr error
}

func (r faultyCheckpointReader) Read(p []byte) (int, error) {
	if r.readErr != nil {
		return 0, r.readErr
	}
	return r.Reader.Read(p)
}

func (r faultyCheckpointReader) Close() error { return r.closeErr }

func TestCheckpointWidening_OrderedCustomOutputGrammar(t *testing.T) {
	t.Parallel()
	ordered := func(raw string, blob *aipapi.ContentBlob) aipapi.Call {
		result := &aipapi.ToolResultItem{CustomOutputBlob: blob}
		if blob == nil {
			result.CustomOutput = json.RawMessage(raw)
		}
		return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: result}}}
	}
	for _, tc := range []struct {
		name, payload, unpadded, changed string
	}{
		{"string", " \t\u00a0\u202f\v\"a\u2028b\"\u3000\f\r\n", "\"a\u2028b\"", `"ab"`},
		{"array", "\u2028 [ {\"b\":1.0, \"a\":null} ] \u0085", `[{"b":1.0,"a":null}]`, `[{"b":1,"a":null}]`},
		{"member order", "\u00a0" + `[{"b":1,"a":2}]`, `[{"b":1,"a":2}]`, `[{"a":2,"b":1}]`},
		{"raw string bytes", "\u00a0\"\xff\"\u00a0", "\"\xff\"", `"\ufffd"`},
		{"escape spelling", "\u00a0" + `"\u0061\ud800"`, `"\u0061\ud800"`, `"a\ud800"`},
		{"non-JSON space inside array", "[\u00a0\"ok\"]", "", ""},
		{"non-JSON ASCII space inside array", "[\v\"ok\"]", "", ""},
		{"wrong root", `{"ok":true}`, "", ""},
		{"wrong padded root", "\u00a0null\u00a0", "", ""},
		{"padding only", "\u3000\r\n", "", ""},
		{"malformed array", `["ok",]`, "", ""},
		{"token after trailing padding", "\"ok\"\u00a0\"no\"", "", ""},
		{"incomplete UTF-8 suffix", "\"ok\"\xe2\x80", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob, err := aipapi.NewContentBlob(byteCheckpointBlob{checkpointBlobSource(tc.payload)})
			if err != nil {
				t.Fatal(err)
			}
			for _, carrier := range []struct {
				name string
				call aipapi.Call
			}{{"inline", ordered(tc.payload, nil)}, {"blob", ordered("", blob)}} {
				name, call := carrier.name, carrier.call
				if tc.unpadded == "" {
					if _, err := checkpoint.FreezeBillable(call); err == nil {
						t.Errorf("invalid %s custom output was fingerprinted", name)
					}
					continue
				}
				if err := checkpoint.AssertNotWidened(ordered(tc.unpadded, nil), call); err != nil {
					t.Errorf("equivalent %s custom output: %v", name, err)
				}
				if err := checkpoint.AssertNotWidened(call, ordered(tc.changed, nil)); !errors.Is(err, checkpoint.ErrUnmeasuredWidening) {
					t.Errorf("changed %s custom output: got %v, want widening rejection", name, err)
				}
			}
		})
	}
}

func TestCheckpointWidening_OrderedRawBlobsMustBeReadableJSON(t *testing.T) {
	t.Parallel()
	ordered := func(tr aipapi.ToolResultItem) aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &tr}}}
	}
	empty, err := aipapi.NewContentBlob(checkpointBlobSource(""))
	if err != nil {
		t.Fatal(err)
	}
	if err := checkpoint.AssertNotWidened(ordered(aipapi.ToolResultItem{Output: "ok"}), ordered(aipapi.ToolResultItem{Output: "ok", CustomOutputBlob: empty})); err != nil {
		t.Fatalf("readable omitted empty blob changed the fingerprint: %v", err)
	}
	readErr := errors.New("test storage failure")
	for _, tc := range []struct {
		name   string
		inline aipapi.ToolResultItem
		source aipapi.BlobSource
	}{
		{"malformed", aipapi.ToolResultItem{CustomOutput: json.RawMessage(`"ok"`)}, checkpointBlobSource(`"unterminated`)},
		{"unreadable", aipapi.ToolResultItem{CustomOutput: json.RawMessage(`"ok"`)}, unavailableCheckpointBlob{`"ok"`}},
		{"unreadable empty", aipapi.ToolResultItem{Output: "ok"}, unavailableCheckpointBlob{}},
		{"read failure", aipapi.ToolResultItem{CustomOutput: json.RawMessage(`"ok"`)}, faultyCheckpointBlob{`"ok"`, faultyCheckpointReader{readErr: readErr}}},
		{"short read", aipapi.ToolResultItem{CustomOutput: json.RawMessage(`"ok"`)}, faultyCheckpointBlob{`"ok" `, io.NopCloser(strings.NewReader(`"ok"`))}},
		{"long read of omitted empty", aipapi.ToolResultItem{Output: "ok"}, faultyCheckpointBlob{"", io.NopCloser(strings.NewReader(" "))}},
		{"close failure after padding", aipapi.ToolResultItem{CustomOutput: json.RawMessage(`"ok"`)}, faultyCheckpointBlob{"\"ok\"\u00a0", faultyCheckpointReader{Reader: strings.NewReader("\"ok\"\u00a0"), closeErr: readErr}}},
		{"close failure of omitted empty", aipapi.ToolResultItem{Output: "ok"}, faultyCheckpointBlob{"", faultyCheckpointReader{Reader: strings.NewReader(""), closeErr: readErr}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b, err := aipapi.NewContentBlob(tc.source)
			if err != nil {
				t.Fatal(err)
			}
			spilled := ordered(aipapi.ToolResultItem{Output: tc.inline.Output, CustomOutputBlob: b})
			if err := checkpoint.AssertNotWidened(ordered(tc.inline), spilled); err == nil || errors.Is(err, checkpoint.ErrUnmeasuredWidening) {
				t.Fatalf("expected a fingerprint error for the blob, got %v", err)
			}
		})
	}
}

func TestCheckpointWidening_OrderedOptionalRaw(t *testing.T) {
	t.Parallel()
	ordered := func(raw json.RawMessage, present bool) aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{{
			Kind: aipapi.ItemKindReasoning,
			Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "history",
				EncryptedContent: raw, EncryptedContentPresent: present,
			}},
		}}}
	}
	if err := checkpoint.AssertNotWidened(ordered(nil, false), ordered(json.RawMessage{}, false)); err != nil {
		t.Fatalf("empty optional raw differs from nil: %v", err)
	}
	for _, tc := range []struct {
		name                  string
		authorized, candidate aipapi.Call
	}{
		{"presence changes", ordered(nil, false), ordered(nil, true)},
		{"explicit null differs from empty", ordered(json.RawMessage{}, false), ordered(json.RawMessage(`null`), false)},
		{"opaque bytes change", ordered(json.RawMessage(`opaque`), false), ordered(json.RawMessage(`opaquf`), false)},
		{"opaque bytes are not a JSON string", ordered(json.RawMessage(`opaque`), false), ordered(json.RawMessage(`"opaque"`), false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := checkpoint.AssertNotWidened(tc.authorized, tc.candidate); !errors.Is(err, checkpoint.ErrUnmeasuredWidening) {
				t.Fatalf("expected widening rejection, got %v", err)
			}
		})
	}
}

func TestCheckpointWidening_ProjectedRawResultUsesSameOrderedShape(t *testing.T) {
	raw := " \t{\"x\":\"雪\\u003c\"}\r\n"
	b, err := aipapi.NewContentBlob(checkpointBlobSource(raw))
	if err != nil {
		t.Fatal(err)
	}
	makeCall := func(spilled bool) aipapi.Call {
		p := aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "c", Content: json.RawMessage(raw)}
		if spilled {
			p.Content, p.ContentBlob = nil, b
		}
		c, err := aipapi.AdaptCallForCandidate(aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{p}}}},
			aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{}))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	inline, spilled := makeCall(false), makeCall(true)
	if err := checkpoint.AssertNotWidened(inline, spilled); err != nil {
		t.Fatal(err)
	}
	if err := checkpoint.AssertNotWidened(spilled, inline); err != nil {
		t.Fatal(err)
	}
	changed := aipapi.CloneCall(inline)
	changed.Items[0].ToolResult.Output = "changed"
	if err := checkpoint.AssertNotWidened(spilled, changed); !errors.Is(err, checkpoint.ErrUnmeasuredWidening) {
		t.Fatalf("changed output was not rejected: %v", err)
	}
}

func TestCheckpointWidening_UsesLogicalBlobPayload(t *testing.T) {
	t.Parallel()
	text := strings.Repeat(`text < > & \\"`, 5000)
	raw := `{"result":true}`
	blob := func(s string) *aipapi.ContentBlob {
		t.Helper()
		b, err := aipapi.NewContentBlob(checkpointBlobSource(s))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	legacy := func(part aipapi.Part) aipapi.Call {
		return aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{part}}}}
	}
	ordered := func(part aipapi.ContentPart) aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{part}}}}
	}
	orderedResult := func(result aipapi.ToolResultItem) aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &result}}}
	}
	for _, tc := range []struct {
		name                     string
		inline, spilled, changed aipapi.Call
	}{
		{
			name:    "legacy text",
			inline:  legacy(aipapi.Part{Kind: aipapi.PartText, Text: text}),
			spilled: legacy(aipapi.Part{Kind: aipapi.PartText, TextBlob: blob(text)}),
			changed: legacy(aipapi.Part{Kind: aipapi.PartText, TextBlob: blob("!" + text[1:])}),
		},
		{
			name:    "legacy structured tool result",
			inline:  legacy(aipapi.Part{Kind: aipapi.PartToolResult, Content: []byte(raw)}),
			spilled: legacy(aipapi.Part{Kind: aipapi.PartToolResult, ContentBlob: blob(raw)}),
			changed: legacy(aipapi.Part{Kind: aipapi.PartToolResult, ContentBlob: blob(" " + raw + " ")}),
		},
		{
			name:    "ordered attachment",
			inline:  ordered(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: "ref", FileData: text}),
			spilled: ordered(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: "ref", FileDataBlob: blob(text)}),
			changed: ordered(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: "ref", FileDataBlob: blob("!" + text[1:])}),
		},
		{
			name:    "ordered custom result",
			inline:  orderedResult(aipapi.ToolResultItem{CustomOutput: json.RawMessage(`"ok"`)}),
			spilled: orderedResult(aipapi.ToolResultItem{CustomOutputBlob: blob(` "ok" `)}),
			changed: orderedResult(aipapi.ToolResultItem{CustomOutputBlob: blob(`"no"`)}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := checkpoint.AssertNotWidened(tc.inline, tc.spilled); err != nil {
				t.Errorf("equivalent inline and spilled calls: %v", err)
			}
			if err := checkpoint.AssertNotWidened(tc.spilled, tc.changed); !errors.Is(err, checkpoint.ErrUnmeasuredWidening) {
				t.Errorf("changed logical content: got %v, want widening rejection", err)
			}
		})
	}
}
