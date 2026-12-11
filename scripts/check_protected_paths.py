#!/usr/bin/env python3
"""Fail a PR that touches a protected path without a person's approval.

Runs from .github/workflows/protected-paths.yml on pull_request_target, so this
script and .github/protected-paths.txt come from the base branch, never from
the PR. It reads the PR's file list and the head commit's statuses through the
API and never checks out or runs PR code.

Env: GITHUB_TOKEN, REPO (owner/name), PR (number), HEAD_SHA,
     APPROVAL_CONTEXT (default review/manual-approval), PATTERNS_FILE.
"""
import fnmatch
import json
import os
import sys
import urllib.request

API = "https://api.github.com"


def get(path):
    req = urllib.request.Request(
        API + path,
        headers={
            "Authorization": "Bearer " + os.environ["GITHUB_TOKEN"],
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
        },
    )
    with urllib.request.urlopen(req, timeout=30) as resp:
        return json.load(resp)


def paged(path):
    page = 1
    while True:
        sep = "&" if "?" in path else "?"
        items = get(f"{path}{sep}per_page=100&page={page}")
        yield from items
        if len(items) < 100:
            return
        page += 1


def load_patterns(path):
    with open(path, encoding="utf-8") as f:
        return [ln.strip() for ln in f if ln.strip() and not ln.lstrip().startswith("#")]


def protected_hits(files, patterns):
    hits = []
    for f in files:
        for name in filter(None, (f.get("filename"), f.get("previous_filename"))):
            if any(fnmatch.fnmatchcase(name, p) for p in patterns):
                hits.append(name)
    return sorted(set(hits))


def approved(statuses, context):
    # The list is newest first; the first status with this context is the current one.
    for s in statuses:
        if s.get("context") == context:
            return s.get("state") == "success"
    return False


def main():
    repo, pr, sha = os.environ["REPO"], os.environ["PR"], os.environ["HEAD_SHA"]
    context = os.environ.get("APPROVAL_CONTEXT", "review/manual-approval")
    patterns = load_patterns(os.environ.get("PATTERNS_FILE", ".github/protected-paths.txt"))

    hits = protected_hits(paged(f"/repos/{repo}/pulls/{pr}/files"), patterns)
    if not hits:
        print("No protected path changed.")
        return 0
    print("Protected paths changed:")
    for h in hits:
        print("  " + h)
    if approved(paged(f"/repos/{repo}/commits/{sha}/statuses"), context):
        print(f"Approved: {context} is success on {sha}.")
        return 0
    print(f"::error::Protected paths changed. A person must set the commit status "
          f"'{context}' to success on {sha}, then re-run this check.")
    return 1


if __name__ == "__main__":
    sys.exit(main())
