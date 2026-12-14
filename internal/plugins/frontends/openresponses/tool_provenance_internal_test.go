package openresponses

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const provenanceToolDecl = `{"type":"function","name":"f","description":"original","parameters":{"type":"object"}}`

func checkProvenanceTool(t *testing.T, call *aipapi.Call) {
	t.Helper()
	if len(call.Tools) != 1 {
		t.Fatalf("got %d tools, want 1", len(call.Tools))
	}
	plain := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(`{"name":"f","parameters":{"type":"object"}}`)))
	pinned := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(`{"description":"original","name":"f","parameters":{"type":"object"}}`)))
	if digest, status := call.Tools[0].OriginalSchemaDigest(false); digest != plain || status != "valid" {
		t.Fatalf("plain certificate %q/%q, want %q/valid", digest, status, plain)
	}
	if digest, status := call.Tools[0].OriginalSchemaDigest(true); digest != pinned || status != "valid" {
		t.Fatalf("description-pinned certificate %q/%q, want %q/valid", digest, status, pinned)
	}
}

// TestToolProvenanceDirectHTTP pins the direct-caller certification path:
// AuthenticateAndDecodeCreate has no frontendpipe scan, so it falls back to
// validating the carrier on the body it decodes. Ambiguous envelopes keep
// openresponses' stricter whole-request rejection.
func TestToolProvenanceDirectHTTP(t *testing.T) {
	for _, tc := range []struct {
		name    string
		members string
		wantErr bool
		want    bool // expect one certified tool
	}{
		{"single", `,"tools":[` + provenanceToolDecl + `]`, false, true},
		{"escaped", `,"t\u006fols":[` + provenanceToolDecl + `]`, false, true},
		{"nested unrelated", `,"ext/tools":{"tools":[],"Tools":[]},"tools":[` + provenanceToolDecl + `]`, false, true},
		{"absent", ``, false, false},
		{"empty", `,"tools":[]`, false, false},
		{"null", `,"tools":null`, false, false},
		{"non-array", `,"tools":{}`, true, false},
		{"exact duplicate", `,"tools":[],"tools":[` + provenanceToolDecl + `]`, true, false},
		{"case alias pair", `,"Tools":[],"tools":[` + provenanceToolDecl + `]`, true, false},
		{"alias only", `,"Tools":[` + provenanceToolDecl + `]`, true, false},
		{"unicode alias pair", `,"tool\u017f":[],"tools":[` + provenanceToolDecl + `]`, true, false},
		{"schema duplicate", `,"tools":[{"type":"function","name":"f","description":"original","parameters":{"x":1,"x":2}}]`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"m","input":[{"type":"message","role":"user","content":"x"}]` + tc.members + `}`)
			decoded, err := AuthenticateAndDecodeCreate(context.Background(), body, DecodeCreateOptions{DefaultRouteSelector: "stub:m"})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("decode accepted ambiguous carrier; tools=%v", decoded.Call.Tools)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.want {
				checkProvenanceTool(t, decoded.Call)
			} else if len(decoded.Call.Tools) != 0 {
				t.Fatalf("got %d tools, want 0", len(decoded.Call.Tools))
			}
		})
	}
}

// TestToolProvenanceWebSocketEnvelope pins WebSocket certification: the
// carrier fact and the raw declaration bytes come from the original frame,
// never from the re-marshaled/spill-compact payload handed to decode.
func TestToolProvenanceWebSocketEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name    string
		members string
		wantErr bool
		want    bool
	}{
		{"single", `,"tools":[` + provenanceToolDecl + `]`, false, true},
		{"escaped", `,"t\u006fols":[` + provenanceToolDecl + `]`, false, true},
		{"absent", ``, false, false},
		{"empty", `,"tools":[]`, false, false},
		{"exact duplicate", `,"tools":[],"tools":[` + provenanceToolDecl + `]`, true, false},
		{"case alias pair", `,"Tools":[],"tools":[` + provenanceToolDecl + `]`, true, false},
		{"alias only", `,"Tools":[` + provenanceToolDecl + `]`, true, false},
		{"unicode alias pair", `,"tool\u017f":[],"tools":[` + provenanceToolDecl + `]`, true, false},
		{"schema duplicate", `,"tools":[{"type":"function","name":"f","description":"original","parameters":{"x":1,"x":2}}]`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := []byte(`{"type":"response.create","model":"m","input":[{"type":"message","role":"user","content":"x"}]` + tc.members + `}`)
			decoded, terr := decodeWSCreateEnvelope(context.Background(), frame, wsTurnDecodeOptions{DefaultRouteSelector: "stub:m"})
			if tc.wantErr {
				if terr == nil {
					t.Fatalf("turn accepted ambiguous carrier; tools=%v", decoded.Call.Tools)
				}
				return
			}
			if terr != nil {
				t.Fatalf("turn error: %+v", terr)
			}
			defer func() { _ = decoded.spill.Close() }()
			if tc.want {
				checkProvenanceTool(t, decoded.Call)
			} else if len(decoded.Call.Tools) != 0 {
				t.Fatalf("got %d tools, want 0", len(decoded.Call.Tools))
			}
		})
	}

	t.Run("spilled history keeps original carrier fact", func(t *testing.T) {
		history := strings.Repeat("x", 2*spill.Threshold)
		frame := []byte(`{"type":"response.create","model":"m","input":[{"type":"message","role":"user","content":"` + history + `"}],"tools":[` + provenanceToolDecl + `]}`)
		decoded, terr := decodeWSCreateEnvelope(context.Background(), frame, wsTurnDecodeOptions{DefaultRouteSelector: "stub:m"})
		if terr != nil {
			t.Fatalf("turn error: %+v", terr)
		}
		defer func() { _ = decoded.spill.Close() }()
		checkProvenanceTool(t, decoded.Call)
	})
}

// TestCertifyToolDeclarationsEvidenceGuard exercises the certification guard
// directly, because the strict codec rejects ambiguous carriers before
// certification on every production path today: the guard exists so a
// future strictness change cannot quietly start certifying them.
func TestCertifyToolDeclarationsEvidenceGuard(t *testing.T) {
	rawOne := []byte(`[` + provenanceToolDecl + `]`)
	cleanBody := []byte(`{"tools":[` + provenanceToolDecl + `]}`)
	dupBody := []byte(`{"tools":[` + provenanceToolDecl + `],"tools":[` + provenanceToolDecl + `]}`)
	newCall := func() *aipapi.Call {
		return &aipapi.Call{Tools: []aipapi.ToolDef{{Name: "f", Description: "original", Parameters: []byte(`{"type":"object"}`)}}}
	}
	assertBoth := func(t *testing.T, call *aipapi.Call, wantDigest, wantStatus string) {
		t.Helper()
		for _, pin := range []bool{false, true} {
			if digest, status := call.Tools[0].OriginalSchemaDigest(pin); digest != wantDigest || status != wantStatus {
				t.Fatalf("pin=%t certificate %q/%q, want %q/%q", pin, digest, status, wantDigest, wantStatus)
			}
		}
	}
	plain := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(`{"name":"f","parameters":{"type":"object"}}`)))

	t.Run("known invalid carrier invalidates", func(t *testing.T) {
		call := newCall()
		certifyToolDeclarations(call, dupBody, rawOne, toolCarrierEvidence{known: true, valid: false, rawTools: rawOne})
		assertBoth(t, call, "", "invalid")
	})
	t.Run("unknown evidence falls back to body carrier", func(t *testing.T) {
		call := newCall()
		certifyToolDeclarations(call, dupBody, rawOne, toolCarrierEvidence{})
		assertBoth(t, call, "", "invalid")
	})
	t.Run("unknown evidence clean body certifies", func(t *testing.T) {
		call := newCall()
		certifyToolDeclarations(call, cleanBody, rawOne, toolCarrierEvidence{})
		digest, status := call.Tools[0].OriginalSchemaDigest(false)
		if digest != plain || status != "valid" {
			t.Fatalf("certificate %q/%q, want %q/valid", digest, status, plain)
		}
	})
	t.Run("name mismatch withholds certification", func(t *testing.T) {
		call := newCall()
		mismatched := []byte(`[{"type":"function","name":"OTHER","parameters":{"evil":1}}]`)
		certifyToolDeclarations(call, cleanBody, mismatched, toolCarrierEvidence{known: true, valid: true, rawTools: mismatched})
		assertBoth(t, call, "", "unavailable")
	})
	t.Run("count mismatch withholds certification", func(t *testing.T) {
		call := newCall()
		two := []byte(`[` + provenanceToolDecl + `,` + provenanceToolDecl + `]`)
		certifyToolDeclarations(call, cleanBody, two, toolCarrierEvidence{known: true, valid: true, rawTools: two})
		assertBoth(t, call, "", "unavailable")
	})
}

// TestToolProvenanceDeclarationEdges pins declaration-shape semantics that
// follow from this decoder being flat-only: a nested `function` member is
// ignored by decode and must be ignored by certification, while missing
// parameters or aliased keys withhold the certificate instead of failing
// decode.
func TestToolProvenanceDeclarationEdges(t *testing.T) {
	decodeTool := func(t *testing.T, decl string) aipapi.ToolDef {
		t.Helper()
		body := []byte(`{"model":"m","input":[{"type":"message","role":"user","content":"x"}],"tools":[` + decl + `]}`)
		decoded, err := AuthenticateAndDecodeCreate(context.Background(), body, DecodeCreateOptions{DefaultRouteSelector: "stub:m"})
		if err != nil {
			t.Fatal(err)
		}
		if len(decoded.Call.Tools) != 1 {
			t.Fatalf("got %d tools, want 1", len(decoded.Call.Tools))
		}
		return decoded.Call.Tools[0]
	}

	t.Run("mixed flat and nested certifies flat fields", func(t *testing.T) {
		tool := decodeTool(t, `{"type":"function","name":"f","description":"outer","parameters":{"type":"object"},"function":{"name":"g","description":"inner","parameters":{"evil":1}}}`)
		plain := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(`{"name":"f","parameters":{"type":"object"}}`)))
		pinned := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(`{"description":"outer","name":"f","parameters":{"type":"object"}}`)))
		if digest, status := tool.OriginalSchemaDigest(false); digest != plain || status != "valid" {
			t.Fatalf("plain certificate %q/%q, want %q/valid", digest, status, plain)
		}
		if digest, status := tool.OriginalSchemaDigest(true); digest != pinned || status != "valid" {
			t.Fatalf("pinned certificate %q/%q, want %q/valid", digest, status, pinned)
		}
	})
	t.Run("parameters absent is unavailable", func(t *testing.T) {
		tool := decodeTool(t, `{"type":"function","name":"f","description":"d"}`)
		for _, pin := range []bool{false, true} {
			if digest, status := tool.OriginalSchemaDigest(pin); digest != "" || status != "unavailable" {
				t.Fatalf("pin=%t certificate %q/%q, want unavailable", pin, digest, status)
			}
		}
	})
	t.Run("parameters null certifies over null", func(t *testing.T) {
		tool := decodeTool(t, `{"type":"function","name":"f","parameters":null}`)
		plain := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(`{"name":"f","parameters":null}`)))
		if digest, status := tool.OriginalSchemaDigest(false); digest != plain || status != "valid" {
			t.Fatalf("plain certificate %q/%q, want %q/valid", digest, status, plain)
		}
		if digest, status := tool.OriginalSchemaDigest(true); digest != "" || status != "unavailable" {
			t.Fatalf("pinned certificate %q/%q, want unavailable without description", digest, status)
		}
	})
	t.Run("aliased name key is unavailable", func(t *testing.T) {
		tool := decodeTool(t, `{"type":"function","Name":"f","parameters":{}}`)
		for _, pin := range []bool{false, true} {
			if digest, status := tool.OriginalSchemaDigest(pin); digest != "" || status != "unavailable" {
				t.Fatalf("pin=%t certificate %q/%q, want unavailable", pin, digest, status)
			}
		}
	})
}
