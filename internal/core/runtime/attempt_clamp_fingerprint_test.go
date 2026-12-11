package runtime

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
)

// clampPreviewExecutor builds an executor whose only authority slot is the
// supplied clamp preview provider.
func clampPreviewExecutor(provider authority.AttemptProvider) *Executor {
	e := &Executor{}
	e.AttemptCoordinator = &authoritycoord.AttemptCoordinator{Slots: []authoritycoord.AttemptSlot{{
		ID: "clamp", Class: authoritycoord.AttemptPriorityHardSpend, Provider: provider, Strength: authority.StrengthRequired,
	}}}
	return e
}

func TestPreviewClampBillableFreeze(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		counted           bool
		wantBillableOpens int
	}{
		// The loop only narrows the output bound, so billable content cannot
		// change and the required blob validation is the single capture. A count
		// service sees the mutable call, so each exposure is checked again.
		{name: "owned working call", wantBillableOpens: 1},
		{name: "counted working call", counted: true, wantBillableOpens: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := &clampFingerprintSource{text: strings.Repeat("payload\n", 10_000)}
			blob, err := aipapi.NewContentBlob(source)
			if err != nil {
				t.Fatal(err)
			}
			call := aipapi.Call{ID: "req", Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}, {Kind: aipapi.ContentPartText, Text: "original"}}}}}
			inline := aipapi.CloneCall(call)
			inline.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: source.text}
			provider := &previewClampProvider{id: "clamp", clampValue: 42}
			e := clampPreviewExecutor(provider)
			if tc.counted {
				e.AdminCountService = accountingapp.NewService(accountingapp.ServiceConfig{Mode: accountingapp.ModeLocalOnly}, nil,
					localCountCallOnly{fn: func(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
						return accountingapp.CountResult{InputTokens: 10}, nil
					}})
			}

			clamps, ran, err := e.previewAndApplyAttemptClamps(t.Context(), &call, authorityCandidate(), "a", "b")
			if err != nil || !ran || len(clamps) != 1 || clamps[0].Value != 42 || provider.previewCalls.Load() != 2 {
				t.Fatalf("preview clamps=%v ran=%v iterations=%d: %v", clamps, ran, provider.previewCalls.Load(), err)
			}
			if call.Options.MaxOutputTokens == nil || *call.Options.MaxOutputTokens != 42 {
				t.Fatalf("preview did not install the 42-token bound")
			}
			if source.opens != tc.wantBillableOpens {
				t.Errorf("blob opened %d times during clamp preview, want %d", source.opens, tc.wantBillableOpens)
			}
			want, err := checkpoint.FreezeBillable(inline)
			if err != nil {
				t.Fatal(err)
			}
			got, err := checkpoint.FreezeBillable(call)
			if err != nil || got.Fingerprint != want.Fingerprint {
				t.Fatalf("previewed spill digest=%x want inline digest=%x: %v", got.Fingerprint, want.Fingerprint, err)
			}
		})
	}
}

// TestPreviewClampRejectsCountedContentMutation keeps the pre-exposure capture
// honest: a count service that rewrites shared content is rejected in the loop,
// so no narrowed bound is installed on a call whose billable bytes changed.
func TestPreviewClampRejectsCountedContentMutation(t *testing.T) {
	t.Parallel()
	source := &clampFingerprintSource{text: strings.Repeat("payload\n", 10_000)}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	call := aipapi.Call{ID: "req", Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}, {Kind: aipapi.ContentPartText, Text: "original"}}}}}
	provider := &previewClampProvider{id: "clamp", clampValue: 42}
	e := clampPreviewExecutor(provider)
	var calls int
	e.AdminCountService = accountingapp.NewService(accountingapp.ServiceConfig{Mode: accountingapp.ModeLocalOnly}, nil,
		localCountCallOnly{fn: func(_ context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
			calls++
			if calls == 2 {
				in.Call.Items[0].Content[1].Text = "changed by counter"
			}
			return accountingapp.CountResult{InputTokens: 10}, nil
		}})

	clamps, ran, err := e.previewAndApplyAttemptClamps(t.Context(), &call, authorityCandidate(), "a", "b")
	if !ran || !errors.Is(err, checkpoint.ErrUnmeasuredWidening) || clamps != nil {
		t.Fatalf("counted content mutation: clamps=%v ran=%v err=%v", clamps, ran, err)
	}
	if call.Options.MaxOutputTokens != nil {
		t.Fatalf("rejected preview installed MaxOutputTokens=%d", *call.Options.MaxOutputTokens)
	}
	if source.opens != 3 {
		t.Errorf("blob opened %d times, want 3 (one capture plus one check per exposure)", source.opens)
	}
}

type stagedClampProvider struct {
	previewClampProvider
}

func (p *stagedClampProvider) PreviewAttempt(_ context.Context, in authority.AttemptAdmission) (authority.Decision, error) {
	p.previewCalls.Add(1)
	return authority.Decision{
		Kind: authority.DecisionAllow, ProviderID: p.id,
		Clamps: []authority.Clamp{{Kind: authority.ClampMaxOutputTokens, Value: max(40, in.Exposure.Output.TokenCount-20)}},
	}, nil
}

func TestPreviewClampBillableFreezeFourIterations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		counted   bool
		wantReads int
	}{
		{name: "owned ordered call", wantReads: 1},
		{name: "counted ordered call", counted: true, wantReads: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := &clampFingerprintSource{text: strings.Repeat("ordered history\n", 1_000)}
			blob, err := aipapi.NewContentBlob(source)
			if err != nil {
				t.Fatal(err)
			}
			call := aipapi.Call{ID: "req", Options: aipapi.GenerationOptions{MaxOutputTokens: new(100)}, Items: []aipapi.Item{{
				Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}, {Kind: aipapi.ContentPartText, Text: "original"}},
			}}}
			want := aipapi.CloneCall(call)
			want.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: source.text}
			provider := &stagedClampProvider{previewClampProvider: previewClampProvider{id: "clamp"}}
			e := clampPreviewExecutor(provider)
			if tc.counted {
				e.AdminCountService = accountingapp.NewService(accountingapp.ServiceConfig{Mode: accountingapp.ModeLocalOnly}, nil,
					localCountCallOnly{fn: func(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
						return accountingapp.CountResult{InputTokens: 10}, nil
					}})
			}
			clamps, ran, err := e.previewAndApplyAttemptClamps(t.Context(), &call, authorityCandidate(), "a", "b")
			if err != nil || !ran || len(clamps) != 1 || clamps[0].Value != 40 || provider.previewCalls.Load() != 4 {
				t.Fatalf("clamps=%v ran=%v iterations=%d: %v", clamps, ran, provider.previewCalls.Load(), err)
			}
			if call.Options.MaxOutputTokens == nil || *call.Options.MaxOutputTokens != 40 {
				t.Fatal("preview did not install the 40-token bound")
			}
			if source.opens != tc.wantReads {
				t.Errorf("ordered blob opened %d times during preview, want %d", source.opens, tc.wantReads)
			}
			if err := checkpoint.AssertNotWidened(want, call); err != nil {
				t.Fatalf("preview changed ordered billable content: %v", err)
			}
		})
	}
}

// TestPreviewClampRejectsCountedOrderedMutation rejects an ordered call whose
// content changed while the count service held it, before any clamp is applied.
func TestPreviewClampRejectsCountedOrderedMutation(t *testing.T) {
	t.Parallel()
	source := &clampFingerprintSource{text: strings.Repeat("ordered history\n", 1_000)}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	call := aipapi.Call{ID: "req", Options: aipapi.GenerationOptions{MaxOutputTokens: new(100)}, Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}, {Kind: aipapi.ContentPartText, Text: "original"}},
	}}}
	provider := &stagedClampProvider{previewClampProvider: previewClampProvider{id: "clamp"}}
	e := clampPreviewExecutor(provider)
	e.AdminCountService = accountingapp.NewService(accountingapp.ServiceConfig{Mode: accountingapp.ModeLocalOnly}, nil,
		localCountCallOnly{fn: func(_ context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
			if *in.Call.Options.MaxOutputTokens == 60 {
				in.Call.Items[0].Content[1].Text = "changed by counter"
			}
			return accountingapp.CountResult{InputTokens: 10}, nil
		}})

	clamps, ran, err := e.previewAndApplyAttemptClamps(t.Context(), &call, authorityCandidate(), "a", "b")
	if !ran || !errors.Is(err, checkpoint.ErrUnmeasuredWidening) || clamps != nil {
		t.Fatalf("counted ordered mutation: clamps=%v ran=%v err=%v", clamps, ran, err)
	}
	if call.Options.MaxOutputTokens == nil || *call.Options.MaxOutputTokens != 100 {
		t.Fatalf("rejected preview changed the authorized bound: %v", call.Options.MaxOutputTokens)
	}
	if source.opens != 4 {
		t.Errorf("ordered blob opened %d times, want 4 (one capture plus one check per counted iteration)", source.opens)
	}
}

// TestPreviewClampRequiredValidationFailsClosed keeps blob reads and ordered
// shape validation in the owned, unexposed loop even though no consumer will
// compare that proof.
func TestPreviewClampRequiredValidationFailsClosed(t *testing.T) {
	t.Parallel()
	unreadable, err := aipapi.NewContentBlob(&unreadableClampSource{text: "unreadable"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		call aipapi.Call
	}{
		{name: "unreadable blob", call: aipapi.Call{ID: "req", Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: unreadable}}}}}},
		{name: "invalid ordered shape", call: aipapi.Call{ID: "req", Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "body", TextBlob: unreadable}},
		}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider := &previewClampProvider{id: "clamp", clampValue: 42}
			e := clampPreviewExecutor(provider)
			call := aipapi.CloneCall(tc.call)
			_, ran, err := e.previewAndApplyAttemptClamps(t.Context(), &call, authorityCandidate(), "a", "b")
			if !ran || err == nil {
				t.Fatalf("required validation: ran=%v err=%v", ran, err)
			}
			if provider.previewCalls.Load() != 0 {
				t.Fatalf("required validation must fail before the preview callback runs; callback ran %d times", provider.previewCalls.Load())
			}
			if call.Options.MaxOutputTokens != nil {
				t.Fatalf("failed validation installed MaxOutputTokens=%d", *call.Options.MaxOutputTokens)
			}
		})
	}
}

// TestPreviewClampRejectsUnsupportedClamp keeps the bounded strict contract:
// an unknown kind or a negative bound fails closed and leaves the call intact.
func TestPreviewClampRejectsUnsupportedClamp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		clamp authority.Clamp
	}{
		{name: "unknown kind", clamp: authority.Clamp{Kind: "max_input_tokens", Value: 1}},
		{name: "negative bound", clamp: authority.Clamp{Kind: authority.ClampMaxOutputTokens, Value: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider := &rawClampProvider{previewClampProvider: previewClampProvider{id: "clamp"}, clamps: []authority.Clamp{tc.clamp}}
			e := clampPreviewExecutor(provider)
			limit := 100
			call := aipapi.Call{ID: "req", Options: aipapi.GenerationOptions{MaxOutputTokens: &limit}}
			clamps, ran, err := e.previewAndApplyAttemptClamps(t.Context(), &call, authorityCandidate(), "a", "b")
			if !ran || err == nil || clamps != nil {
				t.Fatalf("unsupported clamp: clamps=%v ran=%v err=%v", clamps, ran, err)
			}
			if call.Options.MaxOutputTokens == nil || *call.Options.MaxOutputTokens != 100 {
				t.Fatalf("rejected clamp changed the bound: %v", call.Options.MaxOutputTokens)
			}
		})
	}
}

type rawClampProvider struct {
	previewClampProvider
	clamps []authority.Clamp
}

func (p *rawClampProvider) PreviewAttempt(context.Context, authority.AttemptAdmission) (authority.Decision, error) {
	p.previewCalls.Add(1)
	return authority.Decision{Kind: authority.DecisionAllow, ProviderID: p.id, Clamps: p.clamps}, nil
}

// unreadableClampSource fails on read so the required blob validation in the
// preview loop stays fail-closed.
type unreadableClampSource struct {
	text string
}

func (s *unreadableClampSource) Len() int64       { return int64(len(s.text)) }
func (s *unreadableClampSource) SHA256() [32]byte { return sha256.Sum256([]byte(s.text)) }
func (s *unreadableClampSource) Open() (io.ReadCloser, error) {
	return nil, errors.New("clamp preview fixture: unreadable blob")
}

func BenchmarkPreviewClampFourIterations(b *testing.B) {
	for _, tc := range []struct {
		name    string
		counted bool
	}{
		{name: "owned"},
		// The count service sees the mutable call, so this path keeps one
		// content check per exposure: the residual guarded cost.
		{name: "counted", counted: true},
	} {
		for _, size := range []int{64 << 10, 1 << 20} {
			b.Run(fmt.Sprintf("%s/%dKiB", tc.name, size>>10), func(b *testing.B) {
				const n = 200
				unit := "The quick brown fox jumps over the lazy dog; func main() { fmt.Println(42) }\n"
				per := size / n
				text := strings.Repeat(unit, (per+len(unit)-1)/len(unit))[:per]
				base := aipapi.Call{ID: "req", Options: aipapi.GenerationOptions{MaxOutputTokens: new(100)}, Items: []aipapi.Item{textMessageItem(aipapi.RoleSystem, "You are a coding agent.")}}
				for i := range n {
					role := aipapi.RoleUser
					if i%2 == 1 {
						role = aipapi.RoleAssistant
					}
					base.Items = append(base.Items, textMessageItem(role, text))
				}
				provider := &stagedClampProvider{previewClampProvider: previewClampProvider{id: "clamp"}}
				e := clampPreviewExecutor(provider)
				if tc.counted {
					e.AdminCountService = accountingapp.NewService(accountingapp.ServiceConfig{Mode: accountingapp.ModeLocalOnly}, nil,
						localCountCallOnly{fn: func(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
							return accountingapp.CountResult{InputTokens: 10}, nil
						}})
				}
				ctx, cand := b.Context(), authorityCandidate()
				b.ReportAllocs()
				for b.Loop() {
					call := base
					clamps, ran, err := e.previewAndApplyAttemptClamps(ctx, &call, cand, "a", "b")
					if err != nil || !ran || len(clamps) != 1 || clamps[0].Value != 40 || call.Options.MaxOutputTokens == nil || *call.Options.MaxOutputTokens != 40 {
						b.Fatalf("clamps=%v ran=%v: %v", clamps, ran, err)
					}
				}
				if got := int(provider.previewCalls.Load()); got != 4*b.N {
					b.Fatalf("preview calls=%d, want %d", got, 4*b.N)
				}
			})
		}
	}
}

func TestBackendIngressBillableFreezeRejectsPreflightMutation(t *testing.T) {
	t.Parallel()
	e, _, backend, aLegID := newAuthorityRuntimeTestExecutorWithStore(t, nil)
	req := orderedAuthorityOpenRequest(t, aLegID, &attemptBudget{max: 1})
	holder := &checkpoint.RequestHolder{}
	req.reqFacts.metering = holder
	source := &clampFingerprintSource{text: "readable billable content"}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	req.reqFacts.baseline.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
	e.Preflight = accountingpreflight.NewChecker(authorityAdmissionCountFunc(func(_ context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
		if len(holder.BackendIngress) != 0 {
			in.Call.Items[0].Content = append(in.Call.Items[0].Content, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "not authorized"})
		}
		return accountingapp.CountResult{InputTokens: 10}, nil
	}), accountingpreflight.Config{Enabled: true, Mode: accountingpreflight.ModeAdvisory})
	_, err = e.evaluateAndOpenCandidate(t.Context(), req, candidatePlan{cand: authorityCandidate()})
	if !errors.Is(err, checkpoint.ErrUnmeasuredWidening) || backend.openCalls.Load() != 0 {
		t.Fatalf("post-freeze counter mutation: opens=%d err=%v", backend.openCalls.Load(), err)
	}
}

func TestBackendIngressOwnedCallRequiresOnlyOneBillableRead(t *testing.T) {
	e, _, backend, aLegID := newAuthorityRuntimeTestExecutorWithStore(t, nil)
	req := orderedAuthorityOpenRequest(t, aLegID, &attemptBudget{max: 1})
	req.reqFacts.metering = &checkpoint.RequestHolder{}
	source := &clampFingerprintSource{text: "readable billable content"}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	req.reqFacts.baseline.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
	out, err := e.evaluateAndOpenCandidate(t.Context(), req, candidatePlan{cand: authorityCandidate()})
	if err != nil || backend.openCalls.Load() != 1 || out.ready == nil {
		t.Fatalf("open calls=%d err=%v", backend.openCalls.Load(), err)
	}
	defer out.ready.Dispose(t.Context(), nil)
	if source.opens != 1 {
		t.Fatalf("owned billable call read %d times, want 1", source.opens)
	}
}

func TestBackendIngressBillableFreezeRejectsClampCallbackMutation(t *testing.T) {
	e, _, backend, aLegID := newAuthorityRuntimeTestExecutorWithStore(t, nil)
	req := orderedAuthorityOpenRequest(t, aLegID, &attemptBudget{max: 1})
	holder := &checkpoint.RequestHolder{}
	req.reqFacts.metering = holder
	provider := &previewClampProvider{id: "clamp", clampValue: 42}
	e.AttemptCoordinator = &authoritycoord.AttemptCoordinator{Slots: []authoritycoord.AttemptSlot{{
		ID: provider.id, Class: authoritycoord.AttemptPriorityHardSpend, Provider: provider, Strength: authority.StrengthRequired,
	}}}
	be := e.Backends["backend-1"]
	be.IgnoresAuthorityMaxOutputTokensClamp = func(call aipapi.Call) bool {
		if len(holder.BackendIngress) != 0 {
			call.Items[0].Content[0].Text = "unexpected rewrite"
		}
		return false
	}
	e.Backends["backend-1"] = be
	_, err := e.evaluateAndOpenCandidate(t.Context(), req, candidatePlan{cand: authorityCandidate()})
	if !errors.Is(err, checkpoint.ErrUnmeasuredWidening) || backend.openCalls.Load() != 0 {
		t.Fatalf("clamp callback mutation: opens=%d err=%v", backend.openCalls.Load(), err)
	}
}

type clampFingerprintSource struct {
	text  string
	opens int
}

func (s *clampFingerprintSource) Len() int64       { return int64(len(s.text)) }
func (s *clampFingerprintSource) SHA256() [32]byte { return sha256.Sum256([]byte(s.text)) }
func (s *clampFingerprintSource) Open() (io.ReadCloser, error) {
	s.opens++
	return io.NopCloser(strings.NewReader(s.text)), nil
}
