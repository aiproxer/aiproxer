package frontendid

import "context"

type key struct{}

// With records the executing frontend's own ID, independently of the
// transport authentication classification.
func With(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, key{}, id)
}

// From returns the executing frontend ID, or empty if unknown.
func From(ctx context.Context) string {
	id, _ := ctx.Value(key{}).(string)
	return id
}
