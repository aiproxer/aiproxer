package modelregistry

import (
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/routing"
)

// ResolveNamedModel finds a single registry destination, preferring canonical
// matches. Multiple destinations in the matching tier are ambiguous.
func (v BoundView) ResolveNamedModel(name string) routing.NamedModelMatch {
	if v.pub == nil || v.pub.reg == nil {
		return routing.NamedModelMatch{}
	}
	return v.pub.reg.resolveNamedModel(strings.TrimSpace(name))
}

func (r *Registry) resolveNamedModel(name string) routing.NamedModelMatch {
	switch rows := r.byCanonical[name]; len(rows) {
	case 0:
		return r.byNative[name]
	case 1:
		return namedModelDestination(rows[0])
	default:
		return routing.NamedModelMatch{Ambiguous: true}
	}
}

func namedModelDestination(row BackendModel) routing.NamedModelMatch {
	return routing.NamedModelMatch{BackendID: row.BackendID, CanonicalID: row.CanonicalID}
}
