// Package server exposes kb.Service as MCP tools. Identity comes only from the verified token,
// never from tool arguments.
package server

import (
	"context"

	"github.com/Kouzi99/trimrag/internal/authz"
	"github.com/Kouzi99/trimrag/internal/kb"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type searchIn struct {
	Query string `json:"query" jsonschema:"what to look for, in natural language"`
	TopK  int    `json:"top_k,omitempty" jsonschema:"number of results (1-20, default 5)"`
}
type searchOut struct {
	Results []kb.Hit `json:"results"`
}
type listOut struct {
	Documents []kb.DocInfo `json:"documents"`
}
type addIn struct {
	Title      string   `json:"title"`
	Text       string   `json:"text" jsonschema:"document body, markdown"`
	Principals []string `json:"principals" jsonschema:"groups that may read it after approval; must be groups you belong to"`
}
type addOut struct {
	DocID  string `json:"doc_id"`
	Status string `json:"status"`
}
type approveIn struct {
	DocID string `json:"doc_id"`
}
type approveOut struct {
	DocID  string `json:"doc_id"`
	Status string `json:"status"`
}

func New(svc *kb.Service, version string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "trimrag", Version: version}, nil)
	f := false

	mcp.AddTool(s, &mcp.Tool{Name: "search", Description: "Semantic search in the knowledge base. Returns only passages the current user may read.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(ctx context.Context, req *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, searchOut, error) {
			c, err := authz.CallerFrom(req)
			if err != nil {
				return nil, searchOut{}, err
			}
			if in.TopK == 0 {
				in.TopK = 5
			}
			hits, err := svc.Search(ctx, c, in.Query, in.TopK)
			return nil, searchOut{Results: hits}, err
		})

	mcp.AddTool(s, &mcp.Tool{Name: "list_documents", Description: "List documents the current user may read, including their status.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, listOut, error) {
			c, err := authz.CallerFrom(req)
			if err != nil {
				return nil, listOut{}, err
			}
			docs, err := svc.List(ctx, c)
			return nil, listOut{Documents: docs}, err
		})

	mcp.AddTool(s, &mcp.Tool{Name: "add_document", Description: "Add a document to the knowledge base. It stays pending (visible to you and approvers) until an approver approves it. Only use when the user explicitly asks to save something.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &f, OpenWorldHint: &f}},
		func(ctx context.Context, req *mcp.CallToolRequest, in addIn) (*mcp.CallToolResult, addOut, error) {
			c, err := authz.CallerFrom(req)
			if err != nil {
				return nil, addOut{}, err
			}
			id, err := svc.Add(ctx, c, in.Title, in.Text, in.Principals)
			return nil, addOut{DocID: id, Status: kb.StatusPending}, err
		})

	mcp.AddTool(s, &mcp.Tool{Name: "approve_document", Description: "Approve a pending uploaded document so its target groups can read it. Approvers only.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &f, OpenWorldHint: &f}},
		func(ctx context.Context, req *mcp.CallToolRequest, in approveIn) (*mcp.CallToolResult, approveOut, error) {
			c, err := authz.CallerFrom(req)
			if err != nil {
				return nil, approveOut{}, err
			}
			err = svc.Approve(ctx, c, in.DocID)
			return nil, approveOut{DocID: in.DocID, Status: kb.StatusApproved}, err
		})
	return s
}
