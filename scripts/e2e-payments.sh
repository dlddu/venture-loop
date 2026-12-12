#!/usr/bin/env bash
# kind e2e: a signed Polar order webhook reaches the ledger once (retries are
# not counted twice), a badly signed one is refused, and the settlement for
# today shows the order with the fee estimate taken off.
# Usage: BASE=http://127.0.0.1:18080 scripts/e2e-payments.sh
set -euo pipefail

BASE="${BASE:-http://127.0.0.1:18080}"
ADMIN="e2e-admin-token-0123456789"
KEY="e2e-webhook-key-0123456789" # base64 of this is POLAR_WEBHOOK_SECRET in deploy/overlays/e2e

post() { # post <webhook-id> <body> <key> → prints the status code
  ts=$(date +%s)
  sig=$(printf '%s.%s.%s' "$1" "$ts" "$2" | openssl dgst -sha256 -hmac "$3" -binary | base64)
  curl -s -o /dev/null -w '%{http_code}' "$BASE/webhooks/polar" \
    -H "webhook-id: $1" -H "webhook-timestamp: $ts" -H "webhook-signature: v1,$sig" -d "$2"
}

expect() { # expect <name> <want> <got>
  [ "$3" = "$2" ] || { echo "::error::$1: want $2, got $3"; exit 1; }
  echo "ok  $1 → $3"
}

paid='{"type":"order.paid","data":{"id":"e2e-order-1","currency":"usd","net_amount":1000,"total_amount":1000,"platform_fee_amount":90,"platform_fee_currency":"usd","product":{"name":"e2e","metadata":{"experiment":"e2e-exp"}}}}'
expect "signed order.paid" 200 "$(post evt_e2e_1 "$paid" "$KEY")"
expect "retry of the same webhook" 200 "$(post evt_e2e_1 "$paid" "$KEY")"
expect "wrong signature" 401 "$(post evt_e2e_2 "$paid" wrong-key)"

line=$(curl -fsS "$BASE/admin/settlement" -H "Authorization: Bearer $ADMIN" \
  | jq -c '.lines[] | select(.experiment == "e2e-exp") | {orders, revenue, fees, fees_estimated, net_profit}')
# Polar reported its fee (90), so nothing is estimated
expect "settlement" '{"orders":1,"revenue":1000,"fees":90,"fees_estimated":0,"net_profit":910}' "$line"
echo "payments e2e passed"
