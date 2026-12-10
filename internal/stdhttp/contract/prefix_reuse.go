package contract

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// PrefixReuse is an internal, generation-bound HTTP binding, not a plugin service plane.
type PrefixReuse struct {
	Store          *prefixreuse.Store
	Bind           func(context.Context, string, string, aipapi.SessionRef, string) (context.Context, prefixreuse.ProbeInput, bool)
	PostDecodeOnly bool // derived-only mount: bind/stage/publish, never wire decoder resume
}

type PrefixReuseMount struct {
	PrefixReuse
	Instance string
}
type prefixReuseMountKey struct{}

func WithPrefixReuseMount(ctx context.Context, binding PrefixReuse, instance string) context.Context {
	if binding.Store == nil || binding.Bind == nil || ctx == nil || instance == "" {
		return ctx
	}
	return context.WithValue(ctx, prefixReuseMountKey{}, PrefixReuseMount{PrefixReuse: binding, Instance: instance})
}

func PrefixReuseMountFromContext(ctx context.Context) PrefixReuseMount {
	if ctx == nil {
		return PrefixReuseMount{}
	}
	v, _ := ctx.Value(prefixReuseMountKey{}).(PrefixReuseMount)
	return v
}
