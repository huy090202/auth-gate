#!/usr/bin/env bash
# Refuse a prod deploy unless the commit is on main and its ci.yml push run, including the stg
# deploy job, concluded success. Fails closed: any API error or odd answer is a refusal.
#   scripts/ci/prod-gate.sh [SHA_INPUT]     (empty means origin/main)
# Reads GITHUB_TOKEN and GITHUB_REPOSITORY. Prints sha=<40 hex> to $GITHUB_OUTPUT, or to stdout
# when that variable is unset. Run it in a checkout with full history (fetch-depth: 0).
set -euo pipefail

die() { echo "error: $*" >&2; exit 1; }

input="${1:-}"
[ -n "${GITHUB_TOKEN:-}" ] || die "GITHUB_TOKEN is not set"
[ -n "${GITHUB_REPOSITORY:-}" ] || die "GITHUB_REPOSITORY is not set"
[ -n "$input" ] || input=origin/main
# An input that looks like an option is never a commit.
case "$input" in -*) die "not a commit: $input" ;; esac

sha="$(git rev-parse --verify "$input^{commit}" 2>/dev/null)" || die "cannot resolve a commit from: $input"
[[ "$sha" =~ ^[0-9a-f]{40}$ ]] || die "resolved value is not a 40-character commit hash"
git merge-base --is-ancestor "$sha" origin/main || die "$sha is not on origin/main"
# A commit from before the prod stage has no backup script, so a prod deploy of it could not make
# its pre-deploy backup and its templates do not know the stage.
git cat-file -e "$sha:scripts/backup/backup.sh" 2>/dev/null || die "$sha predates the prod stage"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
# The token goes into a mode-600 header file, never onto curl's argv.
(umask 077; printf 'Authorization: Bearer %s\n' "$GITHUB_TOKEN" >"$tmp/headers")
printf 'Accept: application/vnd.github+json\nX-GitHub-Api-Version: 2022-11-28\n' >>"$tmp/headers"

# api PATH OUTFILE: GET, and die unless the answer is HTTP 200.
api() {
  local code
  code="$(curl -sS --max-time 20 -o "$2" -w '%{http_code}' -H "@$tmp/headers" "https://api.github.com$1")" \
    || die "request failed: $1"
  [ "$code" = 200 ] || die "GitHub answered HTTP $code for $1"
}

base="/repos/$GITHUB_REPOSITORY/actions"
api "$base/workflows/ci.yml/runs?head_sha=$sha&branch=main&event=push&per_page=100" "$tmp/runs.json"
# Do not trust the query filters alone: select the push run on main for this commit in jq, then
# the newest by created_at (the list order is not trusted).
run="$(jq -c --arg sha "$sha" '[.workflow_runs[]? | select(.head_sha == $sha and .event == "push" and .head_branch == "main")]
  | sort_by(.created_at) | last' "$tmp/runs.json")" \
  || die "malformed answer for the run list"
[ "$run" != null ] || die "no ci.yml push run for $sha"
[ "$(jq -r '.conclusion' <<<"$run")" = success ] || die "the ci.yml run for $sha did not conclude success"
run_id="$(jq -r '.id' <<<"$run")"
[[ "$run_id" =~ ^[0-9]+$ ]] || die "malformed run id"

# The jobs endpoint returns the latest attempt by default.
api "$base/runs/$run_id/jobs?filter=latest&per_page=100" "$tmp/jobs.json"
jq -e '[.jobs[]? | select(.name == "deploy")] | length == 1 and .[0].conclusion == "success"' \
  "$tmp/jobs.json" >/dev/null || die "the deploy job of the ci.yml run for $sha did not conclude success"

if [ -n "${GITHUB_OUTPUT:-}" ]; then echo "sha=$sha" >>"$GITHUB_OUTPUT"; else echo "sha=$sha"; fi
