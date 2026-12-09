package aipruntime_test

// BF403P — the public carrier path.
//
// The typed prepared-send economic profile is carried by exactly one public
// function, BuildWithBilling, and only when the caller supplied it on the
// binding. These rows prove the two inertness facts the card requires:
//
//   * an ordinary Build never carries an attachment, whatever a caller puts on
//     the binding is irrelevant because Build takes no binding at all, and
//   * a BuildWithBilling binding without the attachment keeps today's behavior.
//
// They also prove the attachment's own refusal happens before any host is built:
// an incomplete attachment fails at the public boundary, not inside a served
// request.

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipruntime"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

const (
	bf403pMaterialID = "2f8c1d0e9b7a64530fedcba98765432100ffeeddccbbaa998877665544332211"
	bf403pInstance   = "openai-legacy"
	bf403pModel      = "gpt-4o-mini"
	bf403pProfileID  = "openai.chat.text.fs1"
)

func bf403pProfile() *sdkbilling.PreparedSendProfile {
	return &sdkbilling.PreparedSendProfile{
		BackendInstance:           bf403pInstance,
		Model:                     bf403pModel,
		MaterialID:                bf403pMaterialID,
		EconomicProfileID:         bf403pProfileID,
		InputCeilingSource:        "provider_context_ceiling",
		InputCeilingTokens:        4096,
		CatalogOutputTokens:       8000,
		AllowClientOutputFallback: true,
		OutputIncludesReasoning:   true,
		OutputCapEnforced:         true,
	}
}

func TestFinancialSafetyBF403PCarrierSeam(t *testing.T) {
	t.Run("incomplete_attachment_fails_before_the_host_is_built", func(t *testing.T) {
		// The attachment is refused at the public boundary. The binding is
		// otherwise complete, so the failure is attributable to the attachment
		// rather than to a missing monetary port.
		bad := bf403pProfile()
		bad.MaterialID = ""
		binding := validFacadeBinding(&lifecycleCounters{})
		binding.PreparedSendProfile = bad
		if _, err := aipruntime.BuildWithBilling(context.Background(), aipruntime.Options{ConfigPath: repoConfigPath(t)}, binding); err == nil {
			t.Fatal("an incomplete attachment must be refused before any host is built")
		}
	})

	t.Run("absent_attachment_keeps_the_monetary_entrypoint", func(t *testing.T) {
		counters := &lifecycleCounters{}
		binding := validFacadeBinding(counters)
		if binding.PreparedSendProfile != nil {
			t.Fatal("the fixture must carry no attachment")
		}
		rt, err := aipruntime.BuildWithBilling(context.Background(), aipruntime.Options{ConfigPath: repoConfigPath(t)}, binding)
		if err != nil {
			t.Fatalf("BuildWithBilling without an attachment: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close(context.Background()) })
		if !rt.Ready() {
			t.Fatal("the host must stay ready without an attachment")
		}
	})

	t.Run("ordinary_build_has_no_monetary_binding_at_all", func(t *testing.T) {
		// Build takes no binding, so no attachment can ride on it. This is the
		// compile-time shape of the inertness claim; the runtime seam rows in
		// internal/infra/runtimebundle prove the built backends stay legacy.
		rt, err := aipruntime.Build(context.Background(), aipruntime.Options{ConfigPath: repoConfigPath(t)})
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close(context.Background()) })
		if !rt.Ready() {
			t.Fatal("the ordinary build must stay ready")
		}
	})
}
