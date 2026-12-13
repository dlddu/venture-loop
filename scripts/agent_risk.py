#!/usr/bin/env python3
"""Judge an agent PR's risk and, when its grade allows, turn on auto-merge.

Runs from .github/workflows/agent-risk.yml on pull_request_target, so this
script and .agent/autonomy.yml come from the base branch, never from the PR.
It reads the PR's files through the API and never checks out or runs PR code.

Deterministic rules only (an LLM may only ever raise risk, and none is used):
  - a path in always_human                        -> risk:human
  - more changed lines than low_risk_max_diff_lines -> risk:human
  - a test file removed, or a test file that loses more lines than it gains -> risk:human
  - otherwise                                     -> risk:low
The work kind (bugfix, feature, maintenance) comes from the issue the PR closes
(its bug / feature / maintenance label); unknown is the strictest, feature.
Auto-merge is turned on only when the kind's level is L1 or above and the risk
is low. Branch protection still requires every check.

Env: GITHUB_TOKEN, REPO, PR, AUTONOMY (default .agent/autonomy.yml).
"""
import fnmatch
import json
import os
import re
import sys
import urllib.request

API = "https://api.github.com"
MARK = "<!-- venture-loop agent-risk -->"


def call(method, path, body=None):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(API + path, data=data, method=method, headers={
        "Authorization": "Bearer " + os.environ["GITHUB_TOKEN"],
        "Accept": "application/vnd.github+json",
        "X-GitHub-Api-Version": "2022-11-28",
        "Content-Type": "application/json",
    })
    with urllib.request.urlopen(req, timeout=30) as resp:
        raw = resp.read()
        return json.loads(raw) if raw else None


def paged(path):
    page = 1
    while True:
        sep = "&" if "?" in path else "?"
        items = call("GET", f"{path}{sep}per_page=100&page={page}")
        yield from items
        if len(items) < 100:
            return
        page += 1


def load_autonomy(path):
    """The small YAML subset autonomy.yml uses: top-level keys, a map, a list, an int."""
    conf = {"levels": {}, "always_human": [], "low_risk_max_diff_lines": 0}
    try:
        lines = open(path, encoding="utf-8").read().splitlines()
    except FileNotFoundError:
        return conf
    key = None
    for raw in lines:
        line = re.sub(r"\s+#.*$", "", raw).rstrip()
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        if not line.startswith(" "):
            k, _, v = line.partition(":")
            key, v = k.strip(), v.strip()
            if key == "low_risk_max_diff_lines" and v:
                conf[key] = int(v)
            continue
        item = line.strip()
        if key == "always_human" and item.startswith("- "):
            conf["always_human"].append(item[2:].strip().strip('"\''))
        elif key == "levels" and ":" in item:
            k, _, v = item.partition(":")
            conf["levels"][k.strip()] = v.strip().strip('"\'')
    return conf


def judge(files, conf):
    reasons = []
    total = 0
    for f in files:
        names = [n for n in (f.get("filename"), f.get("previous_filename")) if n]
        total += f.get("additions", 0) + f.get("deletions", 0)
        for n in names:
            hit = next((p for p in conf["always_human"] if fnmatch.fnmatchcase(n, p)), None)
            if hit:
                reasons.append(f"`{n}` 는 항상 사람 경로(`{hit}`)")
        name = f.get("filename", "")
        if name.endswith("_test.go") or any(n.endswith("_test.go") for n in names):
            if f.get("status") in ("removed", "renamed"):
                reasons.append(f"테스트 파일 `{name}` 이 {f.get('status')}")
            elif f.get("deletions", 0) > f.get("additions", 0):
                reasons.append(f"테스트 파일 `{name}` 이 줄었다(+{f.get('additions')} -{f.get('deletions')})")
    limit = conf["low_risk_max_diff_lines"]
    if limit and total > limit:
        reasons.append(f"diff {total}줄 > 상한 {limit}줄")
    return sorted(set(reasons)), total


def kind_of(repo, pr):
    m = re.search(r"(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s+#(\d+)", pr.get("body") or "")
    if not m:
        return "feature"
    issue = call("GET", f"/repos/{repo}/issues/{m.group(1)}")
    labels = {l["name"] for l in issue.get("labels", [])}
    for label, kind in (("bug", "bugfix"), ("maintenance", "maintenance"), ("feature", "feature")):
        if label in labels:
            return kind
    return "feature"


def main():
    repo, number = os.environ["REPO"], os.environ["PR"]
    conf = load_autonomy(os.environ.get("AUTONOMY", ".agent/autonomy.yml"))
    pr = call("GET", f"/repos/{repo}/pulls/{number}")
    files = list(paged(f"/repos/{repo}/pulls/{number}/files"))
    reasons, total = judge(files, conf)
    risk = "human" if reasons else "low"
    kind = kind_of(repo, pr)
    level = conf["levels"].get(kind, "L0")
    automerge = risk == "low" and level in ("L1", "L2", "L3")

    add, drop = f"risk:{risk}", "risk:low" if risk == "human" else "risk:human"
    call("POST", f"/repos/{repo}/issues/{number}/labels", {"labels": [add]})
    try:
        call("DELETE", f"/repos/{repo}/issues/{number}/labels/{drop.replace(':', '%3A')}")
    except urllib.error.HTTPError as e:
        if e.code != 404:
            raise

    body = "\n".join([MARK, f"**판정기**: risk:{risk} · 작업 종류 {kind} · 등급 {level} · diff {total}줄",
                      "", *(f"- {r}" for r in reasons),
                      "", "자동 머지를 켰다." if automerge else "자동 머지 안 함 — 사람이 리뷰·머지한다."])
    mine = [c for c in paged(f"/repos/{repo}/issues/{number}/comments") if MARK in (c.get("body") or "")]
    if mine:
        call("PATCH", f"/repos/{repo}/issues/comments/{mine[-1]['id']}", {"body": body})
    else:
        call("POST", f"/repos/{repo}/issues/{number}/comments", {"body": body})

    if automerge:
        q = {"query": "mutation($id: ID!) { enablePullRequestAutoMerge(input: {pullRequestId: $id, mergeMethod: SQUASH}) { clientMutationId } }",
             "variables": {"id": pr["node_id"]}}
        out = call("POST", "/graphql", q)
        if out.get("errors"):
            print("::warning::auto-merge: " + out["errors"][0].get("message", ""))
    print(body)
    with open(os.environ.get("GITHUB_STEP_SUMMARY", os.devnull), "a") as s:
        s.write(body + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
