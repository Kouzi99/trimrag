package qdrant

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Kouzi99/trimrag/internal/authz"
	"github.com/Kouzi99/trimrag/internal/kb"
)

type oneHot struct{}

// Embed maps texts to fixed 4-d vectors so ranking is predictable.
func (oneHot) Embed(_ context.Context, t []string) ([][]float32, error) {
	out := make([][]float32, len(t))
	for i := range t {
		out[i] = []float32{1, 0, 0, float32(len(t[i])%7) / 10}
	}
	return out, nil
}

// Runs against a real Qdrant: TRIMRAG_TEST_QDRANT_URL=http://127.0.0.1:6333 [TRIMRAG_TEST_QDRANT_KEY=...] go test ./internal/qdrant
func TestLayouts(t *testing.T) {
	url := os.Getenv("TRIMRAG_TEST_QDRANT_URL")
	if url == "" {
		t.Skip("TRIMRAG_TEST_QDRANT_URL not set")
	}
	for _, per := range []bool{false, true} {
		t.Run(fmt.Sprintf("per_principal=%v", per), func(t *testing.T) {
			ctx := context.Background()
			prefix := fmt.Sprintf("trimragtest%d", time.Now().UnixNano())
			st := &Store{URL: url, APIKey: os.Getenv("TRIMRAG_TEST_QDRANT_KEY"), Prefix: prefix, PerPrincipal: per}
			t.Cleanup(func() {
				cols, _ := st.allOr(ctx, nil)
				if !per {
					cols = []string{prefix}
				}
				for _, c := range cols {
					st.ok(ctx, "DELETE", "/collections/"+c, nil)
				}
			})
			if err := st.Ensure(ctx, 4); err != nil {
				t.Fatal(err)
			}
			s := &kb.Service{Store: st, Embed: oneHot{}, Policy: kb.Policy{Uploaders: []string{"dev"}, Approvers: []string{"admin"}}}
			_, err := s.Sync(ctx, "kb", []kb.Doc{
				{Path: "a", Title: "Public", Text: "hello", Principals: []string{"all"}},
				{Path: "d", Title: "DevSales", Text: "shared doc", Principals: []string{"dev", "sales"}},
				{Path: "x", Title: "Admin", Text: "secret", Principals: []string{"admin"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			bob := authz.Caller{Sub: "bob", Principals: []string{"all", "dev", "user:bob"}}
			multi := authz.Caller{Sub: "m", Principals: []string{"all", "dev", "sales", "user:m"}}
			alice := authz.Caller{Sub: "alice", Principals: []string{"all", "admin", "user:alice"}}

			want := func(c authz.Caller, titles ...string) {
				t.Helper()
				hits, err := s.Search(ctx, c, "q", 10)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, h := range hits {
					got = append(got, h.Title)
				}
				slices.Sort(got)
				slices.Sort(titles)
				if !slices.Equal(got, titles) {
					t.Fatalf("%s search: got %v want %v", c.Sub, got, titles)
				}
				docs, _ := s.List(ctx, c)
				if len(docs) != len(titles) {
					t.Fatalf("%s list: got %d docs want %d", c.Sub, len(docs), len(titles))
				}
			}
			want(bob, "Public", "DevSales")
			want(multi, "Public", "DevSales") // doc in two groups appears once
			want(alice, "Public", "Admin")

			id, err := s.Add(ctx, bob, "Runbook", "deploy steps", []string{"dev"})
			if err != nil {
				t.Fatal(err)
			}
			want(multi, "Public", "DevSales") // pending: not visible to other dev members
			want(bob, "Public", "DevSales", "Runbook")
			if err := s.Approve(ctx, alice, id); err != nil {
				t.Fatal(err)
			}
			want(multi, "Public", "DevSales", "Runbook")
			want(alice, "Public", "Admin")

			if st2, err := s.Sync(ctx, "kb", nil); err != nil || st2.Deleted != 3 {
				t.Fatalf("delete sync: %+v %v", st2, err)
			}
			want(bob, "Runbook")
		})
	}
}
