package auth

import "context"

type ctxKey struct{}

func withPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// WithPrincipal attaches a principal for gateway scope checks outside HTTP Boundary.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return withPrincipal(ctx, p)
}

// PrincipalFromContext returns the authenticated principal attached by Boundary.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}
