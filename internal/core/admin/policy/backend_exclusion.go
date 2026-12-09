// Package policy owns transport-independent administrative rule validation.
package policy

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// ValidBackendExclusion checks the shared exact-key and reason contract for
// scoped backend decisions. Store ownership and incarnation checks stay with
// the durable mutation owner.
func ValidBackendExclusion(backend, model, factoryKind, reason string, disabled bool) bool {
	safe := func(text string, max int) bool {
		return len(text) <= max && utf8.ValidString(text) && !strings.ContainsFunc(text, unicode.IsControl) &&
			auth.SanitizeScope(scope.PrincipalScopeView{PrincipalID: scope.Known(text)}) == nil
	}
	pair := backend != "" && model != "" && factoryKind == ""
	kind := factoryKind != "" && backend == "" && model == ""
	return (pair || kind) && safe(backend, 256) && safe(model, 512) && safe(factoryKind, 256) &&
		safe(reason, 256) && (disabled || reason == "")
}
