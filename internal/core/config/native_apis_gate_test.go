package config_test

import (
	"context"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
)

// TestNativeAPIs_GateRED is the real strict-decode gate: a non-empty
// native_apis subtree fails closed in OSS with the Enterprise diagnostic, is
// admitted by the declared capability, and absent/null/empty blocks request no
// Enterprise feature.
func TestNativeAPIs_GateRED(t *testing.T) {
	t.Parallel()
	const raw = "native_apis:\n  openai_batch:\n    enabled: true\n"
	_, err := config.LoadEffective(context.Background(), []byte(raw), config.LoadEffectiveOptions{})
	if err == nil || !strings.Contains(err.Error(), "native_apis requires AIProxer Enterprise") {
		t.Fatalf("OSS load error = %v, want the native_apis Enterprise diagnostic", err)
	}
	if !strings.Contains(err.Error(), `capability "`+config.CapabilityNativeBatch+`"`) {
		t.Fatalf("error = %v, want the named native-batch capability", err)
	}
	_, err = config.LoadEffective(context.Background(), []byte(raw), config.LoadEffectiveOptions{
		Capabilities: config.CapabilitySet{config.CapabilityNativeBatch: true},
	})
	if err != nil {
		t.Fatalf("declared capability must admit the raw subtree: %v", err)
	}
}

func TestNativeAPIs_EmptySubtreesNeedNoCapability(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"server:\n  address: 127.0.0.1:0\n",
		"native_apis:\n",
		"native_apis: {}\n",
	} {
		if _, err := config.LoadEffective(context.Background(), []byte(raw), config.LoadEffectiveOptions{}); err != nil {
			t.Errorf("LoadEffective(%q) = %v, want no Enterprise gate", raw, err)
		}
	}
}

// TestNativeAPIs_BackgroundKeyRefusedInOSS proves the phase 2 background
// subtree is admitted exactly like every other native_apis key: refused in an
// OSS composition with the same Enterprise diagnostic, and admitted when the
// native-batch capability is declared. The Enterprise parser owns the shape of
// the key itself.
func TestNativeAPIs_BackgroundKeyRefusedInOSS(t *testing.T) {
	t.Parallel()
	const raw = "native_apis:\n  openai_background:\n    enabled: false\n"
	_, err := config.LoadEffective(context.Background(), []byte(raw), config.LoadEffectiveOptions{})
	if err == nil || !strings.Contains(err.Error(), "native_apis requires AIProxer Enterprise") {
		t.Fatalf("OSS load error = %v, want the native_apis Enterprise diagnostic", err)
	}
	if !strings.Contains(err.Error(), `capability "`+config.CapabilityNativeBatch+`"`) {
		t.Fatalf("error = %v, want the named native-batch capability", err)
	}
	if _, err := config.LoadEffective(context.Background(), []byte(raw), config.LoadEffectiveOptions{
		Capabilities: config.CapabilitySet{config.CapabilityNativeBatch: true},
	}); err != nil {
		t.Fatalf("declared capability must admit the background subtree: %v", err)
	}
}

func TestNativeAPIs_EnrollmentDoesNotAffectPublicFingerprint(t *testing.T) {
	t.Parallel()
	load := func(record string) config.EffectiveIdentity {
		t.Helper()
		cfg, err := config.LoadEffective(t.Context(), []byte("native_apis:\n  openai_batch:\n    record: "+record+"\n"), config.LoadEffectiveOptions{
			Capabilities: config.CapabilitySet{config.CapabilityNativeBatch: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Identity
	}
	a, b := load("first"), load("second")
	if a.PublicFingerprint != b.PublicFingerprint || a.PrivateDigest == b.PrivateDigest {
		t.Fatal("enrollment changes must affect only the private identity")
	}
}

func TestNativeAPIs_OtherCapabilityDoesNotAdmit(t *testing.T) {
	t.Parallel()
	const raw = "native_apis:\n  openai_batch:\n    enabled: false\n"
	_, err := config.LoadEffective(context.Background(), []byte(raw), config.LoadEffectiveOptions{
		Capabilities: config.CapabilitySet{config.CapabilityBilling: true},
	})
	if err == nil || !strings.Contains(err.Error(), "native_apis requires AIProxer Enterprise") {
		t.Fatalf("error = %v, want the native_apis Enterprise diagnostic", err)
	}
}
