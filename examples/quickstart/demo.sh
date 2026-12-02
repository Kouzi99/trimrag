#!/bin/sh
# Calls trimrag as different users. Needs only curl.
set -e
KC=http://localhost:${KC_PORT:-8080}; MCP=http://localhost:${TRIMRAG_PORT:-8000}/mcp; H=$(mktemp)

token() { curl -sf -d grant_type=password -d client_id=demo-cli -d username="$1" -d password=demo \
  "$KC/realms/demo/protocol/openid-connect/token" | sed -E 's/.*"access_token":"([^"]+)".*/\1/'; }
post() { curl -sf -D "$H" -H "Authorization: Bearer $1" -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' ${3:+-H "Mcp-Session-Id: $3"} -d "$2" "$MCP"; }
call() { # user tool json-args
  t=$(token "$1")
  post "$t" '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"demo","version":"1"}}}' >/dev/null
  s=$(grep -i '^mcp-session-id:' "$H" | cut -d' ' -f2 | tr -d '\r')
  post "$t" '{"jsonrpc":"2.0","method":"notifications/initialized"}' "$s" >/dev/null || true
  post "$t" "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{\"name\":\"$2\",\"arguments\":$3}}" "$s" \
    | sed -n 's/^data: //p' | grep -oE '"title":"[^"]*"|"status":"[^"]*"|forbidden[^,}]*' | sed 's/\\//g' | tr '\n' ' '; echo
}

echo "== no token";            curl -s -o /dev/null -w "HTTP %{http_code}\n" -X POST "$MCP"
echo "== alice (engineering) lists";  call alice list_documents '{}'
echo "== bob (finance) lists";        call bob list_documents '{}'
echo "== bob searches 'how do we deploy'"; call bob search '{"query":"how do we deploy to production","top_k":3}'
echo "== alice uploads a note for engineering"; call alice add_document '{"title":"On-call","text":"# On-call\nPager rotates weekly.","principals":["engineering"]}'
echo "== alice tries to share with finance"; call alice add_document '{"title":"x","text":"y","principals":["finance"]}'
