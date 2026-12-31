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
    -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"request_action\",\"arguments\":{\"action\":\"$1\",\"experiment\":\"e2e\",\"reason\":\"e2e\"}}}" \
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
expect experiment.create "allow/policy"
# experiment.pr checks its params before anything else: a call without files is refused.
expect experiment.pr "deny/invalid_params"
expect experiment.delete "approval/policy"
expect outreach.new "deny/policy"

switch false
expect experiment.pr "deny/writes_disabled"

# A request the policy sends to a person waits at /admin/approvals until someone answers.
pending=$(curl -fsS "$BASE/admin/approvals" -H "Authorization: Bearer $ADMIN" | jq -r '[.[] | select(.request.action == "experiment.delete")][0].id')
[ -n "$pending" ] && [ "$pending" != null ] || { echo "::error::experiment.delete is not waiting for a person"; exit 1; }
answer=$(curl -fsS "$BASE/admin/approvals/$pending" -H "Authorization: Bearer $ADMIN" -d '{"approve":false,"by":"e2e","reason":"e2e"}' | jq -r '"\(.verdict)/\(.outcome)"')
[ "$answer" = "deny/refused" ] || { echo "::error::rejecting an approval: want deny/refused, got $answer"; exit 1; }
echo "ok  approval rejected by a person → $answer"

# Tokens issued through the admin endpoint work at once and stop when revoked.
issued=$(curl -fsS "$BASE/admin/agents" -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"name":"e2e-issued","by":"e2e","reason":"e2e"}' | jq -r .token)
code() { curl -s -o /dev/null -w '%{http_code}' "$BASE/mcp" -H "Authorization: Bearer $1" -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'; }
[ "$(code "$issued")" = 200 ] || { echo "::error::issued token refused"; exit 1; }
echo "ok  issued agent token → 200"
curl -fsS -X DELETE "$BASE/admin/agents/e2e-issued?by=e2e&reason=e2e" -H "Authorization: Bearer $ADMIN"
[ "$(code "$issued")" = 401 ] || { echo "::error::revoked token still accepted"; exit 1; }
echo "ok  revoked agent token → 401"
# Agent runs: the runner is on and its history is readable (no Job starts in kind).
runs=$(curl -fsS "$BASE/admin/runs" -H "Authorization: Bearer $ADMIN" | jq -r 'type')
[ "$runs" = array ] || { echo "::error::/admin/runs: want an array, got $runs"; exit 1; }
echo "ok  /admin/runs → array"
tools=$(curl -fsS "$BASE/mcp" -H "Authorization: Bearer $AGENT" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' | jq -r '[.result.tools[].name] | sort | join(",")')
[ "$tools" = "ask_owner,gateway_status,history,report_instruction,request_action,settlement" ] || { echo "::error::tools: $tools"; exit 1; }
echo "ok  MCP tools → $tools"
q=$(curl -fsS "$BASE/mcp" -H "Authorization: Bearer $AGENT" -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ask_owner","arguments":{"title":"e2e 질문","context":"e2e","options":[{"label":"가","detail":"되돌릴 수 있음"},{"label":"나","detail":"안전"}],"recommend":1,"why":"e2e","default":2,"deadline_hours":4}}}' | jq -r '.result.structuredContent.question')
[ "$q" -gt 0 ] 2>/dev/null || { echo "::error::ask_owner: $q"; exit 1; }
hq=$(curl -fsS "$BASE/mcp" -H "Authorization: Bearer $AGENT" -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"history","arguments":{}}}' | jq -r '.result.structuredContent.questions[-1].title')
[ "$hq" = "e2e 질문" ] || { echo "::error::history questions: $hq"; exit 1; }
echo "ok  ask_owner → question $q, in history"
# Instructions come from the owner's console only: an agent sees the (empty) list and cannot report on one that does not exist.
hi=$(curl -fsS "$BASE/mcp" -H "Authorization: Bearer $AGENT" -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"history","arguments":{}}}' | jq -c '.result.structuredContent.instructions')
[ "$hi" = "[]" ] || { echo "::error::history instructions: $hi"; exit 1; }
ri=$(curl -fsS "$BASE/mcp" -H "Authorization: Bearer $AGENT" -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"report_instruction","arguments":{"id":999999,"state":"done","note":"e2e"}}}' | jq -r '.result.isError')
[ "$ri" = true ] || { echo "::error::report_instruction on an unknown id: isError=$ri"; exit 1; }
echo "ok  instructions → empty list, unknown id refused"
echo "gateway e2e passed"
