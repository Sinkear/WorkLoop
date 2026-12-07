package authscope

import "context"

// claimsKey carries verified scoped-token claims on the request context.
// The full worker token never sets it: handlers use its presence to redact
// platform secrets from responses without changing the route surface.
type claimsKey struct{}

// WithClaims attaches verified claims to a request context.
func WithClaims(ctx context.Context, claims Claims) context.Context {
	return context.WithValue(ctx, claimsKey{}, claims)
}

// ClaimsFromContext returns the verified scoped-token claims, if any.
func ClaimsFromContext(ctx context.Context) (Claims, bool) {
	claims, ok := ctx.Value(claimsKey{}).(Claims)
	return claims, ok
}
