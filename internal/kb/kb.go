// Package kb holds the permission model: every chunk carries the principals allowed to read it,
// and every read is filtered by the caller's principals before ranking.
package kb

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Kouzi99/trimrag/internal/authz"
)

const (
	StatusApproved = "approved"
	StatusPending  = "pending"
	UploadSource   = "upload"
)

var ErrForbidden = errors.New("forbidden")

// MaxUploadBytes caps add_document so one call cannot flood the embedding endpoint.
const MaxUploadBytes = 256 << 10

// MaxUploadChunks caps how many embeddings one add_document may cost.
const MaxUploadChunks = 256

// Chunk is one indexed piece of a document.
type Chunk struct {
	ID         string
	Vector     []float32
	DocID      string
	Source     string
	Path       string
	Title      string
	Text       string
	Hash       string
	Status     string
	UploadedBy string
	Principals []string // who may read it now
	Target     []string // principals after approval (uploads only)
	Index      int
}

type Hit struct {
	DocID      string   `json:"doc_id"`
	Title      string   `json:"title"`
	Source     string   `json:"source"`
	Path       string   `json:"path,omitempty"`
	Status     string   `json:"status"`
	Principals []string `json:"principals"`
	Score      float32  `json:"score"`
	Text       string   `json:"text"`
}

type DocInfo struct {
	DocID      string   `json:"doc_id"`
	Title      string   `json:"title"`
	Source     string   `json:"source"`
	Path       string   `json:"path,omitempty"`
	Status     string   `json:"status"`
	Principals []string `json:"principals"`
	Target     []string `json:"target_principals,omitempty"`
	UploadedBy string   `json:"uploaded_by,omitempty"`
	Hash       string   `json:"-"`
}

// Filter selects documents. A non-nil empty Principals matches nothing (fail closed).
type Filter struct {
	Principals []string
	Source     string
	DocID      string
}

// Store is a vector store adapter.
type Store interface {
	Ensure(ctx context.Context, dim int) error
	Upsert(ctx context.Context, chunks []Chunk) error
	Search(ctx context.Context, vec []float32, principals []string, k int) ([]Hit, error)
	Docs(ctx context.Context, f Filter) ([]DocInfo, error)
	DeleteDoc(ctx context.Context, docID string) error
	SetAccess(ctx context.Context, docID string, principals []string, status string) error
}

// Embedder turns texts into vectors.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// Doc is what a connector yields.
type Doc struct {
	Source     string
	Path       string
	Title      string
	Text       string
	Principals []string
}

type Policy struct {
	Uploaders []string // principals allowed to call Add
	Approvers []string // principals allowed to approve uploads (and see pending ones)
}

type Service struct {
	Store  Store
	Embed  Embedder
	Policy Policy
}

func (s *Service) Search(ctx context.Context, c authz.Caller, query string, k int) ([]Hit, error) {
	if len(c.Principals) == 0 {
		return nil, ErrForbidden
	}
	k = min(max(k, 1), 20)
	v, err := s.Embed.Embed(ctx, []string{query})
	if err != nil {
		return nil, err
	}
	return s.Store.Search(ctx, v[0], c.Principals, k)
}

func (s *Service) List(ctx context.Context, c authz.Caller) ([]DocInfo, error) {
	if len(c.Principals) == 0 {
		return nil, ErrForbidden
	}
	return s.Store.Docs(ctx, Filter{Principals: c.Principals})
}

// Add stores a user-supplied document as pending. It is readable only by its uploader and the
// approvers until approved. Requested principals must be a subset of the caller's own.
func (s *Service) Add(ctx context.Context, c authz.Caller, title, text string, principals []string) (string, error) {
	if !intersects(c.Principals, s.Policy.Uploaders) {
		return "", fmt.Errorf("%w: you may not upload documents", ErrForbidden)
	}
	if strings.TrimSpace(title) == "" || strings.TrimSpace(text) == "" || len(principals) == 0 {
		return "", errors.New("title, text and principals are required")
	}
	if len(title) > 256 || len(text) > MaxUploadBytes {
		return "", fmt.Errorf("title max 256 bytes, text max %d KB", MaxUploadBytes>>10)
	}
	if n := len(Split(title, text, 1500)); n > MaxUploadChunks {
		return "", fmt.Errorf("document splits into %d sections (max %d); merge small sections", n, MaxUploadChunks)
	}
	for _, p := range principals {
		if !slices.Contains(c.Principals, p) {
			return "", fmt.Errorf("%w: you cannot share with %q, you are not a member", ErrForbidden, p)
		}
	}
	id := UploadSource + ":" + shortHash(c.Sub+"\x00"+title+"\x00"+time.Now().String())
	readers := dedupe(append([]string{"user:" + c.Sub}, s.Policy.Approvers...))
	d := Doc{Source: UploadSource, Path: id, Title: title, Text: text, Principals: readers}
	return id, s.index(ctx, id, d, StatusPending, c.Sub, dedupe(principals))
}

func (s *Service) Approve(ctx context.Context, c authz.Caller, docID string) error {
	if !intersects(c.Principals, s.Policy.Approvers) {
		return fmt.Errorf("%w: you may not approve documents", ErrForbidden)
	}
	docs, err := s.Store.Docs(ctx, Filter{DocID: docID})
	if err != nil {
		return err
	}
	if len(docs) == 0 || docs[0].Status != StatusPending {
		return fmt.Errorf("no pending document %q", docID)
	}
	return s.Store.SetAccess(ctx, docID, docs[0].Target, StatusApproved)
}

type SyncStats struct{ Added, Updated, Unchanged, Deleted int }

// Sync makes the store mirror docs for one source: new and changed docs are (re)indexed,
// missing ones deleted. Uploads are never touched by a sync.
func (s *Service) Sync(ctx context.Context, source string, docs []Doc) (SyncStats, error) {
	var st SyncStats
	if source == UploadSource {
		return st, errors.New("source name 'upload' is reserved")
	}
	existing, err := s.Store.Docs(ctx, Filter{Source: source})
	if err != nil {
		return st, err
	}
	have := map[string]string{}
	for _, d := range existing {
		have[d.DocID] = d.Hash
	}
	for _, d := range docs {
		id := source + ":" + d.Path
		h, ok := have[id]
		delete(have, id)
		if ok && h == docHash(d) {
			st.Unchanged++
			continue
		}
		if ok {
			if err := s.Store.DeleteDoc(ctx, id); err != nil {
				return st, err
			}
			st.Updated++
		} else {
			st.Added++
		}
		d.Source = source
		if err := s.index(ctx, id, d, StatusApproved, "", nil); err != nil {
			return st, fmt.Errorf("%s: %w", id, err)
		}
	}
	for id := range have {
		if err := s.Store.DeleteDoc(ctx, id); err != nil {
			return st, err
		}
		st.Deleted++
	}
	return st, nil
}

func (s *Service) index(ctx context.Context, id string, d Doc, status, uploader string, target []string) error {
	parts := Split(d.Title, d.Text, 1500)
	if len(parts) == 0 {
		return nil
	}
	vecs, err := s.Embed.Embed(ctx, parts)
	if err != nil {
		return err
	}
	h := docHash(d)
	chunks := make([]Chunk, len(parts))
	for i, p := range parts {
		chunks[i] = Chunk{ID: pointID(id, i), Vector: vecs[i], DocID: id, Source: d.Source, Path: d.Path, Title: d.Title,
			Text: p, Hash: h, Status: status, UploadedBy: uploader, Principals: d.Principals, Target: target, Index: i}
	}
	return s.Store.Upsert(ctx, chunks)
}

// Split cuts markdown at headings and packs sections into chunks of about max characters.
// Each chunk starts with the document title so it keeps its context.
func Split(title, text string, max int) []string {
	var sections []string
	var cur strings.Builder
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "#") && cur.Len() > 0 {
			sections = append(sections, cur.String())
			cur.Reset()
		}
		cur.WriteString(line + "\n")
	}
	sections = append(sections, cur.String())
	var out []string
	var buf string
	flush := func() {
		if strings.TrimSpace(buf) != "" {
			out = append(out, strings.TrimSpace(title+"\n\n"+strings.TrimSpace(buf)))
		}
		buf = ""
	}
	// one section per chunk; a section with no body (a lone heading) is merged into the next,
	// because one vector over several topics matches none of them well
	for _, sec := range sections {
		for len(sec) > max { // ponytail: hard cut of oversized sections; split on paragraphs if recall suffers
			flush()
			buf = sec[:max]
			sec = sec[max:]
			flush()
		}
		if hasBody(buf) || len(buf)+len(sec) > max {
			flush()
		}
		buf += sec
	}
	flush()
	return out
}

func hasBody(s string) bool {
	for _, l := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "#") {
			return true
		}
	}
	return false
}

func docHash(d Doc) string {
	s := sha256.Sum256([]byte(d.Title + "\x00" + d.Text + "\x00" + strings.Join(d.Principals, ",")))
	return hex.EncodeToString(s[:])
}

func shortHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

// pointID derives a stable UUID-shaped id so re-indexing overwrites the same points.
func pointID(docID string, i int) string {
	b := sha1.Sum([]byte(fmt.Sprintf("%s#%d", docID, i)))
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func intersects(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

func dedupe(in []string) []string {
	var out []string
	for _, s := range in {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
