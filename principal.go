package dock

import (
	"context"
	"slices"

	"github.com/luminyra/seal"
)

// Principal is who calls a tool. It is plain data so that an approval store
// can keep it with a pending call and [Server.Execute] can later run the call
// as the same principal, or as another one the application chooses.
type Principal struct {
	// Subject identifies the caller, such as a user or agent ID.
	Subject string `json:"subject"`
	// Tenant is the tenant the caller acts in, when there is one.
	Tenant string `json:"tenant,omitzero"`
	// Kind tells kinds of callers apart, such as "user" and "agent". dock
	// does not interpret it.
	Kind string `json:"kind,omitzero"`
	// Scopes are the caller's granted scopes.
	Scopes []string `json:"scopes,omitzero"`
	// Attrs carries anything else the application's policy needs.
	Attrs map[string]string `json:"attrs,omitzero"`
}

// HasScopes reports whether p holds every one of scopes.
func (p Principal) HasScopes(scopes ...string) bool {
	for _, s := range scopes {
		if !slices.Contains(p.Scopes, s) {
			return false
		}
	}
	return true
}

// Identity connects dock to an authentication library.
type Identity interface {
	// Principal returns the caller of the request whose context is ctx. An
	// error matching [ErrUnauthenticated] answers HTTP 401; any other error
	// answers 500.
	Principal(ctx context.Context) (Principal, error)
	// Context returns ctx carrying p in the authentication library's own
	// form, so that handlers reading identity the usual way see p when
	// [Server.Execute] runs an approved call outside its original request.
	Context(ctx context.Context, p Principal) context.Context
}

// Seal is the default [Identity]. It reads the verified claims that
// github.com/luminyra/seal's authenticators put in the request context:
// Subject, Tenant and Scopes are the claims' sub, tid and scopes. Requests
// without claims are unauthenticated. For Execute it attaches claims holding
// only those three values with seal.WithClaims, so seal.FromContext and
// seal.RequireScopes work in the handler; Issuer, Audience, expiry and Raw
// are empty.
var Seal Identity = sealIdentity{}

type sealIdentity struct{}

func (sealIdentity) Principal(ctx context.Context) (Principal, error) {
	c, ok := seal.FromContext(ctx)
	if !ok {
		return Principal{}, ErrUnauthenticated
	}
	return Principal{Subject: c.Subject, Tenant: c.Tenant, Scopes: slices.Clone(c.Scopes)}, nil
}

func (sealIdentity) Context(ctx context.Context, p Principal) context.Context {
	return seal.WithClaims(ctx, &seal.Claims{Subject: p.Subject, Tenant: p.Tenant, Scopes: slices.Clone(p.Scopes)})
}

// Static returns an [Identity] under which every request comes from p, for a
// local stdio server whose only user is the one who started it, or for
// tests. Its Context method leaves ctx unchanged apart from dock's own
// principal.
func Static(p Principal) Identity { return staticIdentity{p: p} }

type staticIdentity struct{ p Principal }

func (s staticIdentity) Principal(context.Context) (Principal, error) { return s.p, nil }

func (staticIdentity) Context(ctx context.Context, _ Principal) context.Context { return ctx }

type principalKey struct{}

// PrincipalFrom returns the principal of the tool call running with ctx.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

func withPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}
