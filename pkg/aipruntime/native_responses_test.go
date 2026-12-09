package aipruntime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

// recordingResponsesDelegate records the seam requests it receives so tests can
// prove the public Enterprise seam reaches the SDK carrier without semantics
// loss.
type recordingResponsesDelegate struct {
	calls  []NativeResponsesRequest
	claims bool
}

func (d *recordingResponsesDelegate) ServeResponses(_ context.Context, w http.ResponseWriter, _ *http.Request, in NativeResponsesRequest) bool {
	d.calls = append(d.calls, in)
	if !d.claims {
		return false
	}
	w.WriteHeader(http.StatusAccepted)
	return true
}

type typedNilResponsesDelegate struct{}

func (*typedNilResponsesDelegate) ServeResponses(context.Context, http.ResponseWriter, *http.Request, NativeResponsesRequest) bool {
	return false
}

// TestAttachNativeResponsesDelegate_InertWithoutContribution proves the seam
// stays a nil interface when no delegate is contributed.
func TestAttachNativeResponsesDelegate_InertWithoutContribution(t *testing.T) {
	t.Parallel()
	prod := runtimebundle.ProductionOptions{}
	if err := attachNativeResponsesDelegate(&prod, Options{}, nil); err != nil {
		t.Fatalf("attach without a delegate: %v", err)
	}
	if prod.NativeResponsesSeam != nil {
		t.Fatalf("NativeResponsesSeam = %T, want nil", prod.NativeResponsesSeam)
	}
}

// TestAttachNativeResponsesDelegate_RequiresCapability proves the phase 1 rule:
// a delegate without CapabilityNativeBatch is refused before host construction.
func TestAttachNativeResponsesDelegate_RequiresCapability(t *testing.T) {
	t.Parallel()
	prod := runtimebundle.ProductionOptions{}
	err := attachNativeResponsesDelegate(&prod, Options{NativeResponsesDelegate: &recordingResponsesDelegate{}}, nil)
	if err == nil || !strings.Contains(err.Error(), "Options.NativeResponsesDelegate requires AIProxer Enterprise") {
		t.Fatalf("error = %v, want the Enterprise capability refusal", err)
	}
	if prod.NativeResponsesSeam != nil {
		t.Fatal("refused delegate must not reach production options")
	}
}

// TestAttachNativeResponsesDelegate_RejectsTypedNil proves a typed-nil delegate
// is named before any I/O instead of becoming a live non-nil interface.
func TestAttachNativeResponsesDelegate_RejectsTypedNil(t *testing.T) {
	t.Parallel()
	prod := runtimebundle.ProductionOptions{}
	opts := Options{NativeResponsesDelegate: (*typedNilResponsesDelegate)(nil)}
	err := attachNativeResponsesDelegate(&prod, opts, config.CapabilitySet{config.CapabilityNativeBatch: true})
	if err == nil || !strings.Contains(err.Error(), "Options.NativeResponsesDelegate is typed-nil") {
		t.Fatalf("error = %v, want the typed-nil refusal", err)
	}
}

// TestAttachNativeResponsesDelegate_CarriesRequestFacts proves the carrier maps
// the SDK seam request onto the public seam one-to-one and forwards the claim.
func TestAttachNativeResponsesDelegate_CarriesRequestFacts(t *testing.T) {
	t.Parallel()
	delegate := &recordingResponsesDelegate{claims: true}
	prod := runtimebundle.ProductionOptions{}
	opts := Options{NativeResponsesDelegate: delegate}
	if err := attachNativeResponsesDelegate(&prod, opts, config.CapabilitySet{config.CapabilityNativeBatch: true}); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if prod.NativeResponsesSeam == nil {
		t.Fatal("delegate did not reach production options")
	}
	rec := httptest.NewRecorder()
	claim := prod.NativeResponsesSeam.ServeNativeResponses(context.Background(), rec, httptest.NewRequest(http.MethodPost, "/v1/responses", nil), aipsdk.NativeResponsesSeamRequest{
		Operation:            aipsdk.NativeResponsesSeamOperationCancel,
		ResponseID:           "resp_native",
		DefaultRouteSelector: "openai-responses:gpt-4o",
		RoutePrefixes:        []string{"openai"},
		MaxBodyBytes:         4096,
	})
	if !claim || rec.Code != http.StatusAccepted {
		t.Fatalf("claim = %t, status = %d; want true/202", claim, rec.Code)
	}
	if len(delegate.calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(delegate.calls))
	}
	got := delegate.calls[0]
	if got.Operation != NativeResponsesOperationCancel || got.ResponseID != "resp_native" ||
		got.DefaultRouteSelector != "openai-responses:gpt-4o" || got.MaxBodyBytes != 4096 ||
		len(got.RoutePrefixes) != 1 || got.RoutePrefixes[0] != "openai" {
		t.Fatalf("carried request = %+v", got)
	}
}

// TestBuild_NativeResponsesDelegateRules proves the public Build boundary: the
// capability admits the delegate, a contribution without it fails, and a typed
// nil fails before any listen or upstream work.
func TestBuild_NativeResponsesDelegateRules(t *testing.T) {
	ctx := context.Background()
	path := nativeDogfoodConfigPath(t, "")
	capability := []EnterpriseCapability{CapabilityNativeBatch}

	_, err := Build(ctx, Options{ConfigPath: path, NativeResponsesDelegate: &recordingResponsesDelegate{}})
	if err == nil || !strings.Contains(err.Error(), "Options.NativeResponsesDelegate requires AIProxer Enterprise") {
		t.Fatalf("OSS Build error = %v, want the delegate capability refusal", err)
	}

	_, err = Build(ctx, Options{
		ConfigPath:              path,
		NativeResponsesDelegate: (*typedNilResponsesDelegate)(nil),
		EnterpriseCapabilities:  capability,
	})
	if err == nil || !strings.Contains(err.Error(), "Options.NativeResponsesDelegate is typed-nil") {
		t.Fatalf("typed-nil Build error = %v, want the typed-nil refusal", err)
	}

	rt, err := Build(ctx, Options{
		ConfigPath:              path,
		NativeResponsesDelegate: &recordingResponsesDelegate{},
		EnterpriseCapabilities:  capability,
	})
	if err != nil {
		t.Fatalf("Build with CapabilityNativeBatch: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close(ctx) })
}

// TestBuild_NativeBackgroundSettingsRefusedInOSS proves an OSS deployment whose
// configuration carries the OpenAI background surface refuses startup with the
// Enterprise diagnostic instead of silently ignoring the subtree.
func TestBuild_NativeBackgroundSettingsRefusedInOSS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const settings = "\nnative_apis:\n  openai_background:\n    enabled: false\n"
	path := nativeDogfoodConfigPath(t, settings)
	if _, err := Build(ctx, Options{ConfigPath: path}); err == nil ||
		!strings.Contains(err.Error(), "native_apis requires AIProxer Enterprise") {
		t.Fatalf("OSS Build error = %v, want the native_apis Enterprise diagnostic", err)
	}
}
