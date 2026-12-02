package authz

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

const iss = "https://idp.test/realms/poc"

func setup(t *testing.T) (*Verifier, func(claims map[string]any) string) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	jwk := jose.JSONWebKey{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk}})
	}))
	t.Cleanup(srv.Close)
	sig, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}}, nil)
	sign := func(c map[string]any) string {
		base := map[string]any{"iss": iss, "sub": "u1", "aud": []string{"trimrag", "account"}, "exp": time.Now().Add(time.Hour).Unix(),
			"realm_access": map[string]any{"roles": []string{"dev", "offline_access"}}}
		for k, v := range c {
			if v == nil {
				delete(base, k)
			} else {
				base[k] = v
			}
		}
		s, err := jwt.Signed(sig).Claims(base).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	return New(context.Background(), iss, srv.URL, "trimrag", []string{"realm_access.roles", "groups"}, "all"), sign
}

func TestVerifyValidToken(t *testing.T) {
	v, sign := setup(t)
	ti, err := v.Verify(context.Background(), sign(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := ti.Extra["principals"].([]string)
	for _, want := range []string{"all", "dev", "offline_access", "user:u1"} {
		if !slices.Contains(got, want) {
			t.Fatalf("principals %v missing %q", got, want)
		}
	}
	if ti.UserID != "u1" {
		t.Fatalf("sub = %q", ti.UserID)
	}
}

func TestVerifyRejects(t *testing.T) {
	v, sign := setup(t)
	cases := map[string]string{
		"wrong audience": sign(map[string]any{"aud": "account"}),
		"wrong issuer":   sign(map[string]any{"iss": "https://evil.test"}),
		"expired":        sign(map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}),
		"garbage":        "not-a-jwt",
	}
	other, otherSign := setup(t) // token signed by a different key
	_ = other
	cases["foreign signature"] = otherSign(nil)
	for name, tok := range cases {
		if _, err := v.Verify(context.Background(), tok, nil); !errors.Is(err, auth.ErrInvalidToken) {
			t.Errorf("%s: want ErrInvalidToken, got %v", name, err)
		}
	}
}

func TestPrincipalsGroupsClaim(t *testing.T) {
	got := Principals(map[string]any{"groups": []any{"sales", "", 5}}, []string{"realm_access.roles", "groups"}, "")
	if !slices.Equal(got, []string{"sales"}) {
		t.Fatalf("got %v", got)
	}
}

func TestClaimCannotImpersonateUser(t *testing.T) {
	got := Principals(map[string]any{"groups": []any{"user:alice", "dev"}}, []string{"groups"}, "")
	if slices.Contains(got, "user:alice") {
		t.Fatalf("group claim produced a user principal: %v", got)
	}
}
