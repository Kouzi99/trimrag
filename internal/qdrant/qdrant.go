// Package qdrant is a kb.Store over Qdrant's REST API.
//
// Two layouts:
//   - shared: one collection, every point carries a "principals" list, reads filter on it.
//   - per_principal: one collection per principal ("<prefix>_<principal>"); a chunk is written to the
//     collection of each of its principals, reads only touch the caller's collections and merge by score.
package qdrant

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/Kouzi99/trimrag/internal/kb"
)

type Store struct {
	URL, APIKey, Prefix string
	PerPrincipal        bool
	HTTP                *http.Client
	dim                 int
}

func (s *Store) Ensure(ctx context.Context, dim int) error {
	s.dim = dim
	if s.PerPrincipal {
		return nil // collections are created lazily per principal
	}
	return s.ensure(ctx, s.Prefix)
}

func (s *Store) ensure(ctx context.Context, coll string) error {
	code, _, err := s.do(ctx, "GET", "/collections/"+coll, nil)
	if err != nil || code == 200 {
		return err
	}
	code, b, err := s.do(ctx, "PUT", "/collections/"+coll, map[string]any{"vectors": map[string]any{"size": s.dim, "distance": "Cosine"}})
	if err != nil {
		return err
	}
	if code == 409 { // created concurrently by another trimrag process
		return nil
	}
	if code/100 != 2 {
		return fmt.Errorf("qdrant create %s: %d %s", coll, code, b)
	}
	for _, f := range []string{"principals", "doc_id", "source"} {
		if _, err := s.ok(ctx, "PUT", "/collections/"+coll+"/index?wait=true", map[string]any{"field_name": f, "field_schema": "keyword"}); err != nil {
			return err
		}
	}
	return nil
}

var unsafe = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

func (s *Store) coll(principal string) string {
	return s.Prefix + "_" + unsafe.ReplaceAllString(principal, "_")
}

// collections returns the collections that may hold data for these principals and exist.
func (s *Store) collections(ctx context.Context, principals []string) ([]string, error) {
	if !s.PerPrincipal {
		return []string{s.Prefix}, nil
	}
	var res struct {
		Result struct {
			Collections []struct{ Name string } `json:"collections"`
		} `json:"result"`
	}
	if err := s.getJSON(ctx, "/collections", &res); err != nil {
		return nil, err
	}
	var out []string
	for _, p := range principals {
		c := s.coll(p)
		for _, e := range res.Result.Collections {
			if e.Name == c && !slices.Contains(out, c) {
				out = append(out, c)
			}
		}
	}
	return out, nil
}

func (s *Store) Upsert(ctx context.Context, chunks []kb.Chunk) error {
	byColl := map[string][]map[string]any{}
	for _, c := range chunks {
		p := map[string]any{"id": c.ID, "vector": c.Vector, "payload": map[string]any{
			"doc_id": c.DocID, "source": c.Source, "path": c.Path, "title": c.Title, "text": c.Text, "hash": c.Hash,
			"status": c.Status, "uploaded_by": c.UploadedBy, "principals": c.Principals, "target": c.Target, "chunk": c.Index}}
		if s.PerPrincipal {
			for _, pr := range c.Principals {
				byColl[s.coll(pr)] = append(byColl[s.coll(pr)], p)
			}
		} else {
			byColl[s.Prefix] = append(byColl[s.Prefix], p)
		}
	}
	for coll, pts := range byColl {
		if err := s.ensure(ctx, coll); err != nil {
			return err
		}
		if _, err := s.ok(ctx, "PUT", "/collections/"+coll+"/points?wait=true", map[string]any{"points": pts}); err != nil {
			return err
		}
	}
	return nil
}

func principalFilter(principals []string) map[string]any {
	return map[string]any{"must": []any{map[string]any{"key": "principals", "match": map[string]any{"any": principals}}}}
}

func (s *Store) Search(ctx context.Context, vec []float32, principals []string, k int) ([]kb.Hit, error) {
	if len(principals) == 0 {
		return nil, nil
	}
	colls, err := s.collections(ctx, principals)
	if err != nil {
		return nil, err
	}
	var hits []kb.Hit
	seen := map[string]bool{}
	for _, coll := range colls {
		var res struct {
			Result struct {
				Points []struct {
					ID      any            `json:"id"`
					Score   float32        `json:"score"`
					Payload map[string]any `json:"payload"`
				} `json:"points"`
			} `json:"result"`
		}
		// the principal filter is applied in both layouts: in per_principal it is a second lock
		body := map[string]any{"query": vec, "limit": k, "with_payload": true, "filter": principalFilter(principals)}
		if err := s.postJSON(ctx, "/collections/"+coll+"/points/query", body, &res); err != nil {
			return nil, err
		}
		for _, p := range res.Result.Points {
			id := fmt.Sprint(p.ID)
			if seen[id] { // same chunk copied to several principal collections
				continue
			}
			seen[id] = true
			h := hitFrom(p.Payload)
			h.Score = p.Score
			hits = append(hits, h)
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits, nil
}

func (s *Store) Docs(ctx context.Context, f kb.Filter) ([]kb.DocInfo, error) {
	var must []any
	if f.Principals != nil {
		if len(f.Principals) == 0 {
			return nil, nil
		}
		must = append(must, map[string]any{"key": "principals", "match": map[string]any{"any": f.Principals}})
	}
	if f.Source != "" {
		must = append(must, map[string]any{"key": "source", "match": map[string]any{"value": f.Source}})
	}
	if f.DocID != "" {
		must = append(must, map[string]any{"key": "doc_id", "match": map[string]any{"value": f.DocID}})
	}
	colls, err := s.allOr(ctx, f.Principals)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []kb.DocInfo
	for _, coll := range colls {
		var offset any
		for {
			var res struct {
				Result struct {
					Points []struct {
						Payload map[string]any `json:"payload"`
					} `json:"points"`
					Next any `json:"next_page_offset"`
				} `json:"result"`
			}
			body := map[string]any{"limit": 256, "with_payload": []string{"doc_id", "title", "source", "path", "status", "principals", "target", "uploaded_by", "hash"},
				"with_vector": false, "filter": map[string]any{"must": must}}
			if offset != nil {
				body["offset"] = offset
			}
			if err := s.postJSON(ctx, "/collections/"+coll+"/points/scroll", body, &res); err != nil {
				return nil, err
			}
			for _, p := range res.Result.Points {
				id, _ := p.Payload["doc_id"].(string)
				if seen[id] {
					continue
				}
				seen[id] = true
				h := hitFrom(p.Payload)
				out = append(out, kb.DocInfo{DocID: h.DocID, Title: h.Title, Source: h.Source, Path: h.Path, Status: h.Status,
					Principals: h.Principals, Target: strs(p.Payload["target"]), UploadedBy: str(p.Payload["uploaded_by"]), Hash: str(p.Payload["hash"])})
			}
			if res.Result.Next == nil {
				break
			}
			offset = res.Result.Next
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DocID < out[j].DocID })
	return out, nil
}

// allOr returns the caller's collections, or every trimrag collection for internal (unfiltered) reads.
func (s *Store) allOr(ctx context.Context, principals []string) ([]string, error) {
	if !s.PerPrincipal || principals != nil {
		return s.collections(ctx, principals)
	}
	var res struct {
		Result struct {
			Collections []struct{ Name string } `json:"collections"`
		} `json:"result"`
	}
	if err := s.getJSON(ctx, "/collections", &res); err != nil {
		return nil, err
	}
	var out []string
	for _, c := range res.Result.Collections {
		if strings.HasPrefix(c.Name, s.Prefix+"_") {
			out = append(out, c.Name)
		}
	}
	return out, nil
}

func docFilter(docID string) map[string]any {
	return map[string]any{"must": []any{map[string]any{"key": "doc_id", "match": map[string]any{"value": docID}}}}
}

func (s *Store) DeleteDoc(ctx context.Context, docID string) error {
	colls, err := s.allOr(ctx, nil)
	if err != nil {
		return err
	}
	for _, coll := range colls {
		if _, err := s.ok(ctx, "POST", "/collections/"+coll+"/points/delete?wait=true", map[string]any{"filter": docFilter(docID)}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) SetAccess(ctx context.Context, docID string, principals []string, status string) error {
	if !s.PerPrincipal {
		_, err := s.ok(ctx, "POST", "/collections/"+s.Prefix+"/points/payload?wait=true",
			map[string]any{"payload": map[string]any{"principals": principals, "status": status}, "filter": docFilter(docID)})
		return err
	}
	// per_principal: re-read the points with vectors, delete everywhere, write to the new collections
	colls, err := s.allOr(ctx, nil)
	if err != nil {
		return err
	}
	var chunks []kb.Chunk
	seen := map[string]bool{}
	for _, coll := range colls {
		var res struct {
			Result struct {
				Points []struct {
					ID      any            `json:"id"`
					Vector  []float32      `json:"vector"`
					Payload map[string]any `json:"payload"`
				} `json:"points"`
			} `json:"result"`
		}
		if err := s.postJSON(ctx, "/collections/"+coll+"/points/scroll", map[string]any{"limit": 10000, "with_payload": true, "with_vector": true, "filter": docFilter(docID)}, &res); err != nil {
			return err
		}
		for _, p := range res.Result.Points {
			id := fmt.Sprint(p.ID)
			if seen[id] {
				continue
			}
			seen[id] = true
			pl := p.Payload
			idx, _ := pl["chunk"].(float64)
			chunks = append(chunks, kb.Chunk{ID: id, Vector: p.Vector, DocID: docID, Source: str(pl["source"]), Path: str(pl["path"]),
				Title: str(pl["title"]), Text: str(pl["text"]), Hash: str(pl["hash"]), Status: status, UploadedBy: str(pl["uploaded_by"]),
				Principals: principals, Target: strs(pl["target"]), Index: int(idx)})
		}
	}
	if err := s.DeleteDoc(ctx, docID); err != nil {
		return err
	}
	return s.Upsert(ctx, chunks)
}

func hitFrom(p map[string]any) kb.Hit {
	return kb.Hit{DocID: str(p["doc_id"]), Title: str(p["title"]), Source: str(p["source"]), Path: str(p["path"]),
		Status: str(p["status"]), Principals: strs(p["principals"]), Text: str(p["text"])}
}

func str(v any) string { s, _ := v.(string); return s }

func strs(v any) []string {
	a, _ := v.([]any)
	var out []string
	for _, x := range a {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func (s *Store) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(s.URL, "/")+path, r)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set("api-key", s.APIKey)
	}
	c := s.HTTP
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

func (s *Store) ok(ctx context.Context, method, path string, body any) ([]byte, error) {
	code, b, err := s.do(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	if code/100 != 2 {
		return nil, fmt.Errorf("qdrant %s %s: %d %s", method, path, code, b)
	}
	return b, nil
}

func (s *Store) getJSON(ctx context.Context, path string, out any) error {
	b, err := s.ok(ctx, "GET", path, nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func (s *Store) postJSON(ctx context.Context, path string, body, out any) error {
	b, err := s.ok(ctx, "POST", path, body)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}
