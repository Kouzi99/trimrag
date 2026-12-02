package kb

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Kouzi99/trimrag/internal/authz"
)

// memStore implements Store with the same filter semantics as the real adapters.
type memStore struct{ chunks map[string]Chunk }

func newMem() *memStore { return &memStore{chunks: map[string]Chunk{}} }

func any(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

func (m *memStore) Ensure(context.Context, int) error { return nil }
func (m *memStore) Upsert(_ context.Context, cs []Chunk) error {
	for _, c := range cs {
		m.chunks[c.ID] = c
	}
	return nil
}
func (m *memStore) Search(_ context.Context, _ []float32, p []string, k int) ([]Hit, error) {
	var out []Hit
	for _, c := range m.chunks {
		if any(c.Principals, p) {
			out = append(out, Hit{DocID: c.DocID, Title: c.Title, Status: c.Status, Principals: c.Principals, Text: c.Text})
		}
	}
	return out, nil
}
func (m *memStore) Docs(_ context.Context, f Filter) ([]DocInfo, error) {
	seen := map[string]bool{}
	var out []DocInfo
	for _, c := range m.chunks {
		if (f.Principals != nil && !any(c.Principals, f.Principals)) || (f.Source != "" && c.Source != f.Source) || (f.DocID != "" && c.DocID != f.DocID) || seen[c.DocID] {
			continue
		}
		seen[c.DocID] = true
		out = append(out, DocInfo{DocID: c.DocID, Title: c.Title, Source: c.Source, Status: c.Status, Principals: c.Principals, Target: c.Target, Hash: c.Hash})
	}
	return out, nil
}
func (m *memStore) DeleteDoc(_ context.Context, id string) error {
	for k, c := range m.chunks {
		if c.DocID == id {
			delete(m.chunks, k)
		}
	}
	return nil
}
func (m *memStore) SetAccess(_ context.Context, id string, p []string, st string) error {
	for k, c := range m.chunks {
		if c.DocID == id {
			c.Principals, c.Status = p, st
			m.chunks[k] = c
		}
	}
	return nil
}

type fakeEmbed struct{ calls int }

func (f *fakeEmbed) Embed(_ context.Context, t []string) ([][]float32, error) {
	f.calls += len(t)
	out := make([][]float32, len(t))
	for i := range out {
		out[i] = []float32{1}
	}
	return out, nil
}

var (
	ctx   = context.Background()
	bob   = authz.Caller{Sub: "bob", Principals: []string{"all", "dev", "user:bob"}}
	carol = authz.Caller{Sub: "carol", Principals: []string{"all", "sales", "user:carol"}}
	alice = authz.Caller{Sub: "alice", Principals: []string{"all", "admin", "user:alice"}}
)

func svc() (*Service, *memStore, *fakeEmbed) {
	m, e := newMem(), &fakeEmbed{}
	return &Service{Store: m, Embed: e, Policy: Policy{Uploaders: []string{"dev", "sales", "admin"}, Approvers: []string{"admin"}}}, m, e
}

func titles(docs []DocInfo) []string {
	var t []string
	for _, d := range docs {
		t = append(t, d.Title)
	}
	slices.Sort(t)
	return t
}

func TestSyncAndVisibility(t *testing.T) {
	s, _, e := svc()
	docs := []Doc{
		{Path: "all/a.md", Title: "A", Text: "public", Principals: []string{"all"}},
		{Path: "dev/d.md", Title: "D", Text: "dev only", Principals: []string{"dev"}},
		{Path: "admin/x.md", Title: "X", Text: "secret", Principals: []string{"admin"}},
	}
	st, err := s.Sync(ctx, "kb", docs)
	if err != nil || st.Added != 3 {
		t.Fatalf("sync: %+v %v", st, err)
	}
	if got, _ := s.List(ctx, bob); !slices.Equal(titles(got), []string{"A", "D"}) {
		t.Fatalf("bob sees %v", titles(got))
	}
	hits, _ := s.Search(ctx, carol, "anything", 5)
	for _, h := range hits {
		if h.Title != "A" {
			t.Fatalf("carol got %q", h.Title)
		}
	}
	// second sync: unchanged docs are not re-embedded; changed ACL re-indexes; removed doc deleted
	before := e.calls
	docs[1].Principals = []string{"dev", "sales"}
	st, _ = s.Sync(ctx, "kb", docs[:2])
	if st.Unchanged != 1 || st.Updated != 1 || st.Deleted != 1 || e.calls != before+1 {
		t.Fatalf("resync: %+v embeds=%d", st, e.calls-before)
	}
	if got, _ := s.List(ctx, carol); !slices.Equal(titles(got), []string{"A", "D"}) {
		t.Fatalf("carol after ACL change sees %v", titles(got))
	}
}

func TestNoPrincipalsSeesNothing(t *testing.T) {
	s, _, _ := svc()
	s.Sync(ctx, "kb", []Doc{{Path: "a", Title: "A", Text: "x", Principals: []string{"all"}}})
	if _, err := s.List(ctx, authz.Caller{Sub: "x"}); !errors.Is(err, ErrForbidden) {
		t.Fatal("caller without principals must be refused")
	}
}

func TestUploadRules(t *testing.T) {
	s, _, _ := svc()
	if _, err := s.Add(ctx, bob, "T", "body", []string{"sales"}); !errors.Is(err, ErrForbidden) {
		t.Fatal("bob must not share to a group he is not in")
	}
	if _, err := s.Add(ctx, authz.Caller{Sub: "g", Principals: []string{"all", "guest"}}, "T", "b", []string{"all"}); !errors.Is(err, ErrForbidden) {
		t.Fatal("non-uploader must be refused")
	}
	id, err := s.Add(ctx, bob, "Runbook", "how to deploy", []string{"dev"})
	if err != nil {
		t.Fatal(err)
	}
	// pending: bob and approvers see it, other dev members not yet
	dave := authz.Caller{Sub: "dave", Principals: []string{"all", "dev", "user:dave"}}
	if got, _ := s.List(ctx, dave); len(got) != 0 {
		t.Fatalf("pending doc leaked to dave: %v", titles(got))
	}
	if got, _ := s.List(ctx, alice); len(got) != 1 || got[0].Status != StatusPending {
		t.Fatalf("approver should see pending: %+v", got)
	}
	if err := s.Approve(ctx, bob, id); !errors.Is(err, ErrForbidden) {
		t.Fatal("bob must not approve")
	}
	if err := s.Approve(ctx, alice, id); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.List(ctx, dave); len(got) != 1 || got[0].Status != StatusApproved {
		t.Fatalf("dave should see approved doc: %+v", got)
	}
	if got, _ := s.List(ctx, carol); len(got) != 0 {
		t.Fatal("carol must not see dev doc")
	}
	if err := s.Approve(ctx, alice, id); err == nil {
		t.Fatal("approving twice must fail")
	}
	// a sync never deletes uploads
	if st, _ := s.Sync(ctx, "kb", nil); st.Deleted != 0 {
		t.Fatal("sync deleted an upload")
	}
}

func TestSplit(t *testing.T) {
	text := "# T\nintro\n## A\n" + strings.Repeat("a", 50) + "\n## B\n" + strings.Repeat("b", 50) + "\n"
	parts := Split("T", text, 80)
	if len(parts) < 2 {
		t.Fatalf("want multiple chunks, got %d", len(parts))
	}
	for _, p := range parts {
		if !strings.HasPrefix(p, "T\n") {
			t.Fatalf("chunk lost title: %q", p)
		}
	}
	// a short doc with three topics must not collapse into one chunk
	short := "# Policy\n## Access\nMFA is mandatory for admins, rotate service accounts.\n## Keys\nAPI keys live in Vault, never in git.\n## Incident\nReport leaks to security.\n"
	if n := len(Split("Policy", short, 1500)); n != 3 {
		t.Fatalf("short doc: want 3 chunks (one per section), got %d", n)
	}
	if len(Split("T", "  \n", 80)) != 0 {
		t.Fatal("empty text must give no chunks")
	}
}

func TestUploadSizeLimit(t *testing.T) {
	s, _, _ := svc()
	if _, err := s.Add(ctx, bob, "Big", strings.Repeat("x", MaxUploadBytes+1), []string{"dev"}); err == nil {
		t.Fatal("oversized upload must be refused")
	}
}

func TestUploadAmplification(t *testing.T) {
	s, _, e := svc()
	if _, err := s.Add(ctx, bob, strings.Repeat("t", 300), "body", []string{"dev"}); err == nil {
		t.Fatal("long title must be refused")
	}
	// many tiny sections: each chunk repeats the title, so the embedded volume must still be capped
	text := strings.Repeat("# h\nx\n", (MaxUploadBytes-256)/6)
	if _, err := s.Add(ctx, bob, strings.Repeat("t", 256), text, []string{"dev"}); err == nil {
		t.Fatalf("amplified upload must be refused (embedded %d texts)", e.calls)
	}
}

func TestUploadChunkCountCap(t *testing.T) {
	s, _, _ := svc()
	text := strings.Repeat("# h\nx\n", MaxUploadChunks+1) // small in bytes, many chunks
	if _, err := s.Add(ctx, bob, "T", text, []string{"dev"}); err == nil {
		t.Fatal("upload with too many chunks must be refused")
	}
}
