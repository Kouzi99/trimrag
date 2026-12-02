# trimrag

Permission-aware knowledge base for AI agents, exposed over MCP.

trimrag lets every MCP client (LibreChat, VS Code, Cline, Claude, your own agent) search company documents, while each user only gets passages their identity-provider groups are allowed to read. The name comes from *security trimming*: results are trimmed to the caller's permissions **before** ranking, so nothing the user may not read ever reaches the model.

- **Identity from any OIDC provider.** trimrag is an OAuth resource server: it verifies the JWT itself (signature via JWKS, issuer, audience, expiry) and reads groups/roles from a configurable claim (`realm_access.roles` for Keycloak, `groups` for Entra ID, Okta, Authentik). No valid token, no data. It works standalone or behind an MCP gateway.
- **Permissions set per library, enforced per chunk.** You grant a group access to a folder, repo or upload; every chunk stores the list of principals allowed to read it, and every query filters on the caller's principals.
- **Two storage layouts.** `shared` (one collection, payload filter, the pattern used by enterprise search products) or `per_principal` (one collection per group, a chunk is copied to each of its groups, reads touch only the caller's collections). The principal filter is applied in both layouts.
- **Connectors with incremental sync.** Local folders (`<root>/<group>/...`, works for Obsidian vaults) and Git repositories (READMEs and docs, public or with a read-only token). Unchanged documents are not re-embedded; deleted ones are removed.
- **Uploads from chat, with review.** `add_document` lets members of `uploaders` add a document only for groups they belong to. It stays *pending* (visible to the uploader and `approvers`) until an approver calls `approve_document`. This limits knowledge-base poisoning through prompt injection.
- **Bring your own embeddings.** Any OpenAI-compatible `/embeddings` endpoint: TEI, vLLM, Ollama, OpenAI, a gateway.
- **One static binary** (~10 MB, image ~48 MB with git).

## Where it fits

Use trimrag as **an index**, not as the place where documents live. The source of truth stays in Git, a wiki, Confluence or Notion; trimrag copies it on a schedule so agents can search semantically across all of it with one set of permissions.

| | Live, through the source's own MCP server | Indexed in trimrag |
|---|---|---|
| Data | stays in the source | synced copy in the vector store |
| Permissions | enforced by the source (user's own token) | mapped per library/space to IdP groups |
| Search | the source's keyword search, always fresh | semantic, across sources, as fresh as the last sync |

Both can sit behind the same MCP gateway. Pick per source. `add_document` is for knowledge that has no other home (a note saved from chat); disable it with `uploaders: []` if every document must come from a source system.

## MCP tools

| Tool | Who | What |
|---|---|---|
| `search` | any signed-in user | semantic search over documents the caller may read |
| `list_documents` | any signed-in user | documents the caller may read, with status |
| `add_document` | `uploaders` | add a pending document for some of the caller's own groups |
| `approve_document` | `approvers` | publish a pending document to its target groups |

## How a request flows

```
user ──login──▶ IdP (Keycloak, Entra, Okta…)  ──access token (aud=trimrag, groups)──▶ MCP client
MCP client ──Authorization: Bearer──▶ [optional MCP gateway] ──▶ trimrag
trimrag: verify JWT → principals = groups ∪ {public} ∪ {user:<sub>}
         → vector search with filter principals ∈ caller's principals → results
```

Configure your IdP to put the trimrag audience into access tokens (Keycloak: an *Audience* protocol mapper on the client). If you run a gateway in front (tested with [agentgateway](https://agentgateway.dev)), forward the bearer token to trimrag (`backendAuth: passthrough`); the gateway can add its own per-tool rules on top.

## Try it in five minutes

```sh
git clone https://github.com/Kouzi99/trimrag && cd trimrag/examples/quickstart
docker compose up -d          # Keycloak, Qdrant, Ollama (embeddings), trimrag, ingest
./demo.sh                     # alice (engineering) and bob (finance) see different documents
```

The first start pulls a small embedding model. Users `alice`, `bob`, `carol` (approver), password `demo`. Point any MCP client at `http://localhost:8000/mcp` with a token from the `demo` realm.

## Install

```sh
docker run -v $PWD/trimrag.yaml:/etc/trimrag/trimrag.yaml:ro -p 8000:8000 ghcr.io/kouzi99/trimrag          # MCP at :8000/mcp
docker run -v $PWD/trimrag.yaml:/etc/trimrag/trimrag.yaml:ro ghcr.io/kouzi99/trimrag ingest -c /etc/trimrag/trimrag.yaml -every 5m
```

Binaries for Linux and macOS are on the [releases page](https://github.com/Kouzi99/trimrag/releases). Start from [`trimrag.example.yaml`](trimrag.example.yaml).

Requirements: Qdrant ≥ 1.10, an embeddings endpoint, an OIDC provider.

## Security model and limits

- The server trusts nothing from the client except a verifiable token. Tool arguments never carry identity.
- Permissions are a snapshot taken at sync time: changing a folder's group re-indexes it on the next sync; revocation of a user's group membership is immediate because groups come from the token.
- Whoever can write to a source folder or repo effectively grants access through it. Keep source permissions in line with the groups you map them to.
- Qdrant itself should be private or protected with an API key; anyone with direct database access bypasses the filter.
- Text and Markdown only in v0.1.

## Roadmap

- Per-request scoped Qdrant JWTs (database-enforced isolation as a second lock)
- PDF/DOCX via a Docling server, Notion and Confluence connectors
- Per-group editor/approver roles
- Token exchange (RFC 8693) examples

## Development

```sh
go test ./...
TRIMRAG_TEST_QDRANT_URL=http://127.0.0.1:6333 TRIMRAG_TEST_QDRANT_KEY=... go test ./internal/qdrant   # integration, both layouts
```

## License

Apache-2.0
