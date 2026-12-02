// Package authz verifies OIDC access tokens and turns their claims into principals.
package authz

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Verifier checks signature, issuer, audience and expiry of a JWT access token.
type Verifier struct {
	v      *oidc.IDTokenVerifier
	claims []string
	public string
}

// New builds a Verifier. claimPaths are dotted paths to role/group claims,
// e.g. "realm_access.roles" (Keycloak) or "groups" (Entra, Okta, Authentik).
func New(ctx context.Context, issuer, jwksURL, audience string, claimPaths []string, public string) *Verifier {
	ks := oidc.NewRemoteKeySet(ctx, jwksURL)
	return &Verifier{v: oidc.NewVerifier(issuer, ks, &oidc.Config{ClientID: audience}), claims: claimPaths, public: public}
}

// Verify implements auth.TokenVerifier.
func (v *Verifier) Verify(ctx context.Context, raw string, _ *http.Request) (*auth.TokenInfo, error) {
	tok, err := v.v.Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
	}
	var claims map[string]any
	if err := tok.Claims(&claims); err != nil {
		return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
	}
	p := append(Principals(claims, v.claims, v.public), "user:"+tok.Subject)
	return &auth.TokenInfo{UserID: tok.Subject, Expiration: tok.Expiry, Extra: map[string]any{"principals": p}}, nil
}

// Principals collects string values found at the dotted claim paths, plus the public principal.
func Principals(claims map[string]any, paths []string, public string) []string {
	set := map[string]bool{}
	if public != "" {
		set[public] = true
	}
	for _, path := range paths {
		var cur any = claims
		for _, k := range strings.Split(path, ".") {
			m, ok := cur.(map[string]any)
			if !ok {
				cur = nil
				break
			}
			cur = m[k]
		}
		if s, ok := cur.(string); ok {
			cur = []any{s}
		}
		if arr, ok := cur.([]any); ok {
			for _, x := range arr {
				// "user:" is reserved for per-user principals; a group with that name must not impersonate a user
				if s, ok := x.(string); ok && s != "" && !strings.HasPrefix(s, "user:") {
					set[s] = true
				}
			}
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// Caller is the authenticated user of a tool call.
type Caller struct {
	Sub        string
	Principals []string
}

// CallerFrom reads the verified identity attached by auth.RequireBearerToken. No token, no caller.
func CallerFrom(req *mcp.CallToolRequest) (Caller, error) {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return Caller{}, fmt.Errorf("unauthenticated")
	}
	ti := req.Extra.TokenInfo
	p, _ := ti.Extra["principals"].([]string)
	if ti.UserID == "" || len(p) == 0 {
		return Caller{}, fmt.Errorf("unauthenticated")
	}
	return Caller{Sub: ti.UserID, Principals: p}, nil
}
