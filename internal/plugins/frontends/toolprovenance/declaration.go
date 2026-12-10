// Package toolprovenance captures original declaration evidence before frontend
// normalization. Certificates retain only status and digests, not original content.
package toolprovenance

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"strings"

	"github.com/aiproxer/aiproxer/internal/jcs"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type certificate struct {
	status             string
	plain, description string
}

func (c certificate) SchemaDigest(pin bool) (string, string) {
	if pin {
		if c.status == "valid" && c.description == "" {
			return "", "unavailable"
		}
		return c.description, c.status
	}
	return c.plain, c.status
}

// Declaration is a temporary validated view of the original bytes. Capture must
// precede decoding into string/default-bearing wire structs. Only the resulting
// immutable certificate belongs on the canonical declaration.
type Declaration struct {
	invalid bool
	fields  map[string]jsoncodec.RawMessage
}

// Capture validates the entire declaration envelope, including ignored members.
func Capture(raw []byte) Declaration {
	d := Declaration{invalid: jcs.Validate(raw, aipapi.MaxJSONDepth) != nil}
	if !d.invalid {
		d.invalid = jsoncodec.Unmarshal(raw, &d.fields) != nil || d.fields == nil
	}
	return d
}

type functionFields struct {
	name, description  string
	parameters         jsoncodec.RawMessage
	descriptionPresent bool
}

// Function certifies flat declarations, or nested Chat function declarations.
// Responses enables flat fallback because its decoder supports both forms.
func (d Declaration) Function(nested, flatFallback bool, schemaKey string) aipapi.ToolDeclarationProvenance {
	fields, status := d.function(nested, flatFallback, schemaKey)
	return certify(fields, status)
}

func (d Declaration) function(nested, flatFallback bool, schemaKey string) (functionFields, string) {
	if d.invalid {
		return functionFields{}, "invalid"
	}
	if hasAliases(d.fields) {
		return functionFields{}, "unavailable"
	}
	fields := d.fields
	if nested {
		var inner map[string]jsoncodec.RawMessage
		_ = jsoncodec.Unmarshal(fields["function"], &inner)
		if hasAliases(inner) {
			return functionFields{}, "unavailable"
		}
		if !flatFallback || strings.TrimSpace(stringField(inner["name"])) != "" {
			fields = inner
		} else if stringField(inner["description"]) != "" || len(inner[schemaKey]) > 0 {
			// The Responses decoder can mix nested fields with a flat name; do not
			// certify that lossy fallback as one original declaration.
			return functionFields{}, "unavailable"
		}
	}
	name, description := stringField(fields["name"]), stringField(fields["description"])
	parameters := fields[schemaKey]
	if !isString(fields["name"]) || (len(fields["description"]) > 0 && !isString(fields["description"])) {
		return functionFields{}, "invalid"
	}
	// Do not turn decoder defaults or trimmed names into original evidence.
	if name == "" || name != strings.TrimSpace(name) || len(parameters) == 0 {
		return functionFields{}, "unavailable"
	}
	return functionFields{name, description, parameters, len(fields["description"]) > 0}, "valid"
}

// NamespaceMember includes the original namespace envelope and both original
// names/descriptions in certification of the established reversible projection.
func (d Declaration) NamespaceMember(member Declaration) aipapi.ToolDeclarationProvenance {
	if d.invalid {
		return certificate{status: "invalid"}
	}
	if hasAliases(d.fields) {
		return certificate{status: "unavailable"}
	}
	fields, status := member.function(true, true, "parameters")
	if status != "valid" {
		return certificate{status: status}
	}
	namespace := stringField(d.fields["name"])
	if namespace == "" || namespace != strings.TrimSpace(namespace) {
		return certificate{status: "unavailable"}
	}
	nsDescription := stringField(d.fields["description"])
	if !isString(d.fields["name"]) || (len(d.fields["description"]) > 0 && !isString(d.fields["description"])) {
		return certificate{status: "invalid"}
	}
	if strings.TrimSpace(nsDescription) != "" {
		if strings.TrimSpace(fields.description) == "" {
			fields.description = nsDescription
		} else {
			fields.description = nsDescription + "\n\n" + fields.description
		}
	}
	fields.name = namespace + "__" + fields.name
	fields.descriptionPresent = fields.descriptionPresent || len(d.fields["description"]) > 0
	return certify(fields, "valid")
}

func hasAliases(fields map[string]jsoncodec.RawMessage) bool {
	for key := range fields {
		for _, field := range []string{"name", "description", "parameters", "input_schema", "function", "tools", "type"} {
			if key != field && strings.EqualFold(key, field) {
				return true
			}
		}
	}
	return false
}

func stringField(raw jsoncodec.RawMessage) string {
	var s string
	_ = jsoncodec.Unmarshal(raw, &s)
	return s
}

func isString(raw jsoncodec.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '"'
}

func certify(original functionFields, status string) certificate {
	if status != "valid" {
		return certificate{status: status}
	}
	c := certificate{status: "valid"}
	fields := map[string]any{"name": original.name, "parameters": original.parameters}
	for _, pin := range []bool{false, true} {
		if pin {
			if !original.descriptionPresent {
				continue
			}
			fields["description"] = original.description
		}
		raw, err := jsoncodec.Marshal(fields)
		if err != nil {
			return certificate{status: "invalid"}
		}
		canonical, err := jcs.Canonicalize(raw, aipapi.MaxJSONDepth)
		if err != nil {
			return certificate{status: "invalid"}
		}
		digest := fmt.Sprintf("sha256:%x", sha256.Sum256(canonical))
		if pin {
			c.description = digest
		} else {
			c.plain = digest
		}
	}
	return c
}

// ValidCarrier checks the original top-level tools envelope before encoding/json
// can select the last duplicate or a case-insensitive alias. Other request fields
// are outside declaration certification and keep their existing decode semantics.
func ValidCarrier(body []byte) bool {
	d := jsoncodec.NewDecoder(bytes.NewReader(body))
	if start, err := d.Token(); err != nil || start != jsoncodec.Delim('{') {
		return false
	}
	count := 0
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return false
		}
		if name, ok := key.(string); ok && strings.EqualFold(name, "tools") {
			count++
			if count > 1 || name != "tools" {
				return false
			}
		}
		var value jsoncodec.RawMessage
		if err := d.Decode(&value); err != nil {
			return false
		}
	}
	if _, err := d.Token(); err != nil {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}

// InvalidateCarrier preserves ordinary decoding while preventing ambiguous
// original declaration envelopes from receiving a digest.
func InvalidateCarrier(tools []aipapi.ToolDef) {
	for i := range tools {
		tools[i].OriginalDeclaration = certificate{status: "invalid"}
	}
}
