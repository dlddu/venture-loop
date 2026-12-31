#!/usr/bin/env bash
# One dev run. Started by venture-loop's dev runner as a Job (internal/kube/dev.go).
#
# Clone (main, or the PR branch for a CI fix) → Claude Code changes code with the
# rules in .agent/RULES.md → local checks (gofmt, vet, test -race), with up to two
# rounds of fixes → print the report and the changed files:
#   VL_DEV_RESULT {"result", "checks_ok", "base", "total_cost_usd"}
#   VL_DEV_FILES  <base64 of gzip of [{"path", "content_base64"} | {"path", "delete": true}]>
# The runner opens the PR from these lines. Nothing here commits or pushes.
#
# Exit codes: 0 the run finished (checks_ok says how), 75 usage limit, 124 out of time, 1 other.
set -uo pipefail
: "${VL_RUN:?}" "${VL_REPO:?}" "${VL_TASK_FILE:?}" "${CLAUDE_CODE_OAUTH_TOKEN:?}"
model="${VL_MODEL:-sonnet}"
umask 077
export GOPATH="$HOME/go" GOCACHE="$HOME/.cache/go-build" GOTMPDIR="$HOME/gotmp" GOFLAGS=-mod=readonly
mkdir -p "$HOME/work" "$GOTMPDIR" && cd "$HOME/work" || exit 1
end=$(( $(date +%s) + ${VL_TIMEOUT:-1620} ))
result="" ok=false cost=0 base=""

report() { # report <exit code>
  jq -nc --arg r "${result:0:20000}" --argjson ok "$ok" --arg base "$base" --argjson cost "$cost" \
    '{result: $r, checks_ok: $ok, base: $base, total_cost_usd: $cost}' | sed 's/^/VL_DEV_RESULT /'
  exit "$1"
}

git clone --quiet --depth 50 --branch "${VL_BRANCH:-main}" "$VL_REPO" repo || { result="clone failed"; report 1; }
cd repo || report 1
base=$(git rev-parse HEAD)
rules=$(cat .agent/RULES.md 2>/dev/null || true)
task=$(cat "$VL_TASK_FILE")

tools=(Bash Read Edit Write Glob Grep TodoWrite)
# The run's secrets are outside the clone: never read them. Rules and git internals are not the agent's to edit.
denied=(WebFetch WebSearch "Read(//proc/**)" "Read(//home/agent/.claude/**)" "Read(//task/**)"
        "Edit(.agent/**)" "Write(.agent/**)" "Edit(.git/**)" "Write(.git/**)")
out="$HOME/out.json"; err="$HOME/err.log"

agent() { # agent <prompt>; returns 0, 75, 124 or 1
  local left=$(( end - $(date +%s) ))
  [ "$left" -gt 90 ] || return 124
  local events="$HOME/events-$(date +%s).jsonl"
  # stream-json: every step goes to the pod log as it happens, one short line each, so Alloy
  # ships it to Loki while the pod runs (a finished pod goes with its node, log and all).
  timeout --signal=TERM --kill-after=30 "$left" \
    claude -p "$1" --model "$model" --output-format stream-json --verbose --append-system-prompt "$rules" \
      --no-session-persistence --strict-mcp-config \
      --allowedTools "${tools[@]}" --disallowedTools "${denied[@]}" 2>"$err" | tee "$events" | jq --unbuffered -r '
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
  local rc=${PIPESTATUS[0]}
  cat "$err" >&2
  jq -c 'select(.type == "result")' "$events" 2>/dev/null | tail -n 1 > "$out" || true
  local r; r=$(jq -r '.result // ""' "$out" 2>/dev/null) && [ -n "$r" ] && result="$r"
  cost=$(jq -r --argjson c "$cost" '$c + (.total_cost_usd // 0)' "$out" 2>/dev/null || echo "$cost")
  if [ "$rc" -eq 124 ] || [ "$rc" -eq 137 ]; then return 124; fi
  if [ "$rc" -ne 0 ] || jq -e '.is_error == true' "$out" >/dev/null 2>&1; then
    grep -qiE 'usage limit|limit reached|hit your limit|rate[ _-]?limit|out of (extra )?usage' "$out" "$err" 2>/dev/null && return 75
    return 1
  fi
  return 0
}

checks() { # prints what failed; 0 when all pass
  local o rc=0
  o=$(gofmt -l . 2>&1); [ -z "$o" ] || { echo "## gofmt: 포맷되지 않은 파일"; echo "$o"; rc=1; }
  o=$(go vet ./... 2>&1) || { echo "## go vet"; echo "$o" | tail -60; rc=1; }
  o=$(go test -race -count=1 ./... 2>&1) || { echo "## go test"; echo "$o" | grep -v '^ok ' | tail -150; rc=1; }
  return $rc
}

echo "dev run $VL_RUN: issue ${VL_ISSUE:-?} attempt ${VL_ATTEMPT:-1} on ${VL_BRANCH:-main} @ ${base:0:7}" >&2
agent "$task"; rc=$?
if [ "$rc" -eq 0 ]; then
  for round in 1 2 3; do
    if fail=$(checks); then ok=true; break; fi
    [ "$round" -eq 3 ] && break
    echo "local checks failed (round $round), asking for a fix" >&2
    agent "$(printf '원래 작업:\n\n%s\n\n지금까지 바꾼 것:\n%s\n\n로컬 검사가 실패했다. 고쳐서 통과시킨다. 작업 범위를 넓히지 않고, 테스트를 지우거나 약하게 하지 않는다. 끝나면 규칙의 보고 형식으로 전체 작업을 다시 보고한다.\n\n%s' \
      "$task" "$(git status --short | head -50)" "${fail:0:12000}")"; rc=$?
    [ "$rc" -eq 0 ] || break
  done
  [ "$ok" = true ] || result="${result}"$'\n\n'"(로컬 검사 실패)"$'\n'"${fail:0:4000}"
fi

# The changed files, whatever the agent did with git.
git add -A >/dev/null 2>&1
files=$(git diff --cached --name-status --no-renames "$base" | while IFS=$'\t' read -r st path; do
  if [ "$st" = D ]; then jq -nc --arg p "$path" '{path: $p, delete: true}'
  else base64 -w0 "$path" | jq -Rsc --arg p "$path" '{path: $p, content_base64: .}'; fi
done | jq -sc .)
if [ -n "$files" ] && [ "$files" != "[]" ]; then
  echo "VL_DEV_FILES $(printf '%s' "$files" | gzip -c | base64 -w0)"
fi
case "$rc" in
  0) report 0 ;;
  75|124) report "$rc" ;;
  *) report 1 ;;
esac
