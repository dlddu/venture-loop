#!/usr/bin/env bash
# One agent run. Started by venture-loop's runner as a Job (internal/kube/agents.go).
#
# Exit codes the runner reads:
#   0   the agent finished
#   75  the subscription's usage limit stopped it (the runner skips the rest of the day)
#   124 out of time (VL_TIMEOUT)
#   1   anything else
# The last "VL_RESULT {json}" line is the run's report: the runner stores it in the
# ledger and pushes it to the owner.
set -uo pipefail
: "${VL_GATEWAY_URL:?}" "${VL_AGENT_TOKEN:?}" "${CLAUDE_CODE_OAUTH_TOKEN:?}" "${VL_RUN:?}"
model="${VL_MODEL:-sonnet}"
umask 077
mkdir -p "$HOME/work" && cd "$HOME/work" || exit 1
cp /opt/agent/PLAYBOOK.md CLAUDE.md

jq -n --arg url "$VL_GATEWAY_URL/mcp" --arg auth "Bearer $VL_AGENT_TOKEN" \
  '{mcpServers: {"venture-loop": {type: "http", url: $url, headers: {Authorization: $auth}}}}' > "$HOME/mcp.json"

# A read-only copy of the experiments (public repo). Changes go through experiment.pr.
git clone --quiet --depth 100 https://github.com/dlddu/venture-experiments.git experiments-repo \
  || echo "warning: could not clone venture-experiments" >&2

prompt="venture-loop 에이전트 실행 #${VL_RUN} (계기: ${VL_TRIGGER:-schedule}, 시각: $(TZ=Asia/Seoul date '+%Y-%m-%d %H:%M KST')). CLAUDE.md 의 절차를 따라 이번 실행을 진행하고, 마지막 응답은 CLAUDE.md 의 보고 형식으로 쓴다."

tools=(
  mcp__venture-loop__history mcp__venture-loop__gateway_status mcp__venture-loop__settlement
  mcp__venture-loop__request_action mcp__venture-loop__ask_owner
  mcp__venture-loop__report_instruction
  "Read(./**)" Glob Grep WebFetch WebSearch TodoWrite
)
# Files outside the work directory hold the run's tokens (environment, mcp.json): never read them.
denied=(Bash Write Edit NotebookEdit "Read(//proc/**)" "Read(//home/agent/*.json)" "Read(//home/agent/.claude/**)")
events="$HOME/events.jsonl"; out="$HOME/out.json"; err="$HOME/err.log"
# stream-json: every step goes to the pod log as it happens (Alloy ships running pods' logs to Loki),
# shortened to one line each. The full event stream stays in the pod only.
timeout --signal=TERM --kill-after=30 "${VL_TIMEOUT:-1680}" \
  claude -p "$prompt" --model "$model" --output-format stream-json --verbose \
    --mcp-config "$HOME/mcp.json" --strict-mcp-config --no-session-persistence \
    --allowedTools "${tools[@]}" --disallowedTools "${denied[@]}" \
    2>"$err" | tee "$events" | jq --unbuffered -r '
      def cut(n): if length > n then .[0:n] + "…" else . end;
      def text: if type == "string" then . else tojson end;
      if .type == "assistant" then
        (.message.content[]? |
          if .type == "text" then "say: " + (.text | gsub("\n"; " ") | cut(500))
          elif .type == "tool_use" then "tool: " + .name + " " + (.input | tojson | cut(300))
          else empty end)
      elif .type == "user" then
        (.message.content[]? | select(.type == "tool_result") |
          "tool result" + (if .is_error then " (error)" else "" end) + ": " + (.content | text | gsub("\n"; " ") | cut(200)))
      elif .type == "system" and .subtype == "init" then "start: model " + (.model // "?") + ", tools " + ((.tools // []) | length | tostring)
      else empty end' 2>/dev/null
rc=${PIPESTATUS[0]}
cat "$err" >&2
jq -c 'select(.type == "result")' "$events" 2>/dev/null | tail -n 1 > "$out" || true

report=$(jq -c '{is_error, subtype, num_turns, duration_ms, total_cost_usd, result: ((.result // "") | .[0:4000])}' "$out" 2>/dev/null)
if [ -z "$report" ]; then
  report=$(jq -nc --arg r "$(tail -c 2000 "$err" 2>/dev/null)" '{is_error: true, result: $r}')
fi
echo "VL_RESULT $report"

if [ "$rc" -eq 124 ] || [ "$rc" -eq 137 ]; then exit 124; fi
if [ "$rc" -ne 0 ] || jq -e '.is_error == true' "$out" >/dev/null 2>&1; then
  if grep -qiE 'usage limit|limit reached|hit your limit|rate[ _-]?limit|out of (extra )?usage' "$out" "$err" 2>/dev/null; then
    exit 75
  fi
  exit 1
fi
exit 0
