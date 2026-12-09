package toolprovenance

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestCapture_AliasedFieldsAreUnavailable(t *testing.T) {
	for _, raw := range []string{
		`{"name":"f","Name":"g","parameters":{}}`,
		`{"name":"f","Parameters":{},"parameters":{"x":1}}`,
		`{"function":{"name":"f","Name":"g","parameters":{}}}`,
		`{"name":"f","description":"safe","deſcription":"changed","parameters":{}}`,
	} {
		d := Capture([]byte(raw))
		proof := d.Function(true, true, "parameters")
		if digest, status := proof.SchemaDigest(false); digest != "" || status != "unavailable" {
			t.Fatalf("aliased original certified: %s %s", status, digest)
		}
	}
}

func TestCapture_MissingDescriptionIsUnavailableOnlyWhenPinned(t *testing.T) {
	proof := Capture([]byte(`{"name":"f","parameters":{}}`)).Function(false, false, "parameters")
	if digest, status := proof.SchemaDigest(false); digest == "" || status != "valid" {
		t.Fatalf("unpinned evidence lost: %s %s", status, digest)
	}
	if digest, status := proof.SchemaDigest(true); digest != "" || status != "unavailable" {
		t.Fatalf("defaulted description certified: %s %s", status, digest)
	}
}

func TestCertificate_CloneKeepsOriginalAndSerializationDropsProvenance(t *testing.T) {
	proof := Capture([]byte(`{"name":"f","description":"original","parameters":{"x":1}}`)).Function(false, false, "parameters")
	call := aipapi.Call{Tools: []aipapi.ToolDef{{Name: "f", Description: "original", Parameters: []byte(`{"x":1}`), OriginalDeclaration: proof}}}
	clone := aipapi.CloneCall(call)
	clone.Tools[0].Name = "changed"
	clone.Tools[0].Parameters[5] = '2'
	original, status := call.Tools[0].OriginalSchemaDigest(true)
	if got, gotStatus := clone.Tools[0].OriginalSchemaDigest(true); original == "" || status != "valid" || got != original || gotStatus != status {
		t.Fatalf("clone changed original evidence: %s %s", gotStatus, got)
	}
	raw, err := json.Marshal(call.Tools[0])
	if err != nil {
		t.Fatal(err)
	}
	var decoded aipapi.ToolDef
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if digest, status := decoded.OriginalSchemaDigest(false); digest != "" || status != "unavailable" {
		t.Fatalf("serialized metadata became provenance: %s %s", status, digest)
	}
}

func TestValidCarrier_DuplicateToolsCannotCertify(t *testing.T) {
	for _, raw := range []string{`{"tools":[],"tools":[]}`, `{"tools":[],"\u0074ools":[]}`, `{"TOOLS":[]}`, `{"tools":[],"Tools":[]}`} {
		if ValidCarrier([]byte(raw)) {
			t.Fatalf("ambiguous carrier certified: %s", raw)
		}
	}
	if !ValidCarrier([]byte(`{"messages":[{"content":"x"}],"tools":[]}`)) {
		t.Fatal("ordinary carrier unavailable")
	}
	tools := []aipapi.ToolDef{{OriginalDeclaration: Capture([]byte(`{"name":"f","parameters":{}}`)).Function(false, false, "parameters")}}
	InvalidateCarrier(tools)
	if digest, status := tools[0].OriginalSchemaDigest(false); digest != "" || status != "invalid" {
		t.Fatalf("ambiguous carrier issued digest: %s %s", status, digest)
	}
}
