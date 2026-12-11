#!/usr/bin/env bash
# kind e2e: the deployed gateway refuses every write while the switch is off,
# lets safety actions through, follows policy once a person turns writes on,
# and refuses again when the switch goes back off.
# Usage: BASE=http://127.0.0.1:18080 scripts/e2e-gateway.sh
set -euo pipefail

BASE="${BASE:-http://127.0.0.1:18080}"
AGENT="e2e-agent-token-0123456789"
ADMIN="e2e-admin-token-0123456789"

call() { # call <action> → prints "verdict/reason"
  curl -fsS "$BASE/mcp" -H "Authorization: Bearer $AGENT" -H 'Content-Type: application/json' \
    -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"request_action\",\"arguments\":{\"action\":\"$1\",\"reason\":\"e2e\"}}}" \
    | jq -r '.result.structuredContent | "\(.verdict)/\(.reason)"'
}

switch() { # switch true|false
  curl -fsS "$BASE/admin/writes" -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
    -d "{\"enabled\":$1,\"by\":\"e2e\",\"reason\":\"e2e\"}" >/dev/null
}

expect() { # expect <action> <want>
  got=$(call "$1")
  if [ "$got" != "$2" ]; then
    echo "::error::$1: want $2, got $got"
    exit 1
  fi
  echo "ok  $1 → $got"
}

code=$(curl -s -o /dev/null -w '%{http_code}' "$BASE/mcp" -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}')
[ "$code" = 401 ] || { echo "::error::no token: want 401, got $code"; exit 1; }
echo "ok  no token → 401"

# Every write action in the deployed policy is refused while the switch is off.
writes=$(curl -fsS "$BASE/mcp" -H "Authorization: Bearer $AGENT" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"gateway_status","arguments":{}}}' \
  | jq -r '.result.structuredContent.actions[] | select(.kind == "write") | .name')
[ -n "$writes" ] || { echo "::error::no write actions in gateway_status"; exit 1; }
for a in $writes; do expect "$a" "deny/writes_disabled"; done
expect experiment.pause "allow/policy"

switch true
expect experiment.pr "allow/policy"
expect experiment.delete "approval/policy"
expect outreach.new "deny/policy"

switch false
expect experiment.pr "deny/writes_disabled"
echo "gateway e2e passed"
