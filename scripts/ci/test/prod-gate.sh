#!/usr/bin/env bash
# Hermetic test for prod-gate.sh: a temporary git repo with a main and a side branch, a stub curl
# first in PATH that serves canned JSON, and a throwaway HOME. Nothing reaches GitHub.
# Why: the gate is the only thing between an untested commit and real users, so every way it can
# say yes wrongly (off-main commit, junk input, failed or unfinished run, skipped deploy, no run,
# a broken API) needs a test that shows it says no.
set -euo pipefail

gate="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/prod-gate.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home" "$tmp/repo"
export HOME="$tmp/home" GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
export GITHUB_TOKEN=tok-secret-value GITHUB_REPOSITORY=acme/auth-gate CALLS="$tmp/calls"
unset GITHUB_OUTPUT

# The stub honours `-o FILE` and `-w '%{http_code}'` like the real curl. RUNS and JOBS are the
# bodies; CODE the status; CURL_FAIL=1 makes it exit like a network failure.
cat >"$tmp/bin/curl" <<'STUB'
#!/usr/bin/env bash
echo "curl $*" >>"$CALLS"
[ "${CURL_FAIL:-}" != 1 ] || exit 6
out=""; url=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift ;;
    http*) url="$1" ;;
    -H) case "$2" in @*) [ -f "${2#@}" ] || exit 7 ;; esac; shift ;;
  esac
  shift
done
case "$url" in
  */jobs*) body="${JOBS:-}" ;;
  */runs*) body="${RUNS:-}" ;;
  *) exit 8 ;;
esac
printf '%s' "$body" >"$out"
printf '%s' "${CODE:-200}"
STUB
chmod +x "$tmp/bin/curl"
export PATH="$tmp/bin:$PATH"

cd "$tmp/repo"
git init -q -b main
git config user.email t@example.invalid
git config user.name t
git commit -q --allow-empty -m one
pre_prod_sha="$(git rev-parse HEAD)"
mkdir -p scripts/backup && : >scripts/backup/backup.sh
git add scripts/backup/backup.sh
git commit -q -m two
main_sha="$(git rev-parse HEAD)"
git checkout -q -b side
git commit -q --allow-empty -m side
side_sha="$(git rev-parse HEAD)"
git checkout -q main
git update-ref refs/remotes/origin/main "$main_sha"

# mkrun ID CREATED STATUS CONCLUSION [EVENT] [SHA]: one run object, by default a push run on main.
mkrun() {
  printf '{"id":%s,"created_at":"%s","status":"%s","conclusion":%s,"event":"%s","head_branch":"main","head_sha":"%s"}' \
    "$1" "$2" "$3" "$4" "${5:-push}" "${6:-$main_sha}"
}
runs() { printf '{"workflow_runs":[%s]}' "$(IFS=,; echo "$*")"; }
good_run="$(runs "$(mkrun 7 2026-12-07T10:00:00Z completed '"success"')")"
good_jobs='{"jobs":[{"name":"check","conclusion":"success"},{"name":"deploy","conclusion":"success"}]}'
export RUNS="$good_run" JOBS="$good_jobs"

fail=0
expect() { # expect pass|refuse NAME ARG [ERROR-TEXT]
  local want="$1" name="$2" arg="$3" msg="${4:-}" out rc=0
  out="$(bash "$gate" "$arg" 2>&1)" || rc=$?
  if [ "$want" = pass ] && [ "$rc" = 0 ] && [[ "$out" == "sha=$main_sha" ]]; then echo "ok $name"
  elif [ "$want" = refuse ] && [ "$rc" != 0 ] && ! grep -q "^sha=" <<<"$out" && [[ "$out" == *"error: "*"$msg"* ]]; then echo "ok $name"
  else echo "FAIL $name (rc=$rc): $out"; fail=1; fi
}

expect refuse refuses_not_on_main "$side_sha" "is not on origin/main"
# Why: a rollback to a commit from before the prod stage has no backup script and no prod
# templates; the gate must say so instead of letting the workflow fail half way.
expect refuse refuses_pre_prod_commit "$pre_prod_sha" "predates the prod stage"
expect refuse refuses_junk_input_short "zz9" "cannot resolve a commit"
expect refuse refuses_junk_input_shell "main; rm -rf /" "cannot resolve a commit"
expect refuse refuses_option_like_input "--all" "not a commit"
expect pass accepts_short_sha "${main_sha:0:7}"
expect pass accepts_empty_means_main ""
expect pass accepts_good "$main_sha"

RUNS="$(runs "$(mkrun 7 2026-12-07T10:00:00Z completed '"failure"')")" \
  expect refuse refuses_failed_run "$main_sha" "did not conclude success"
RUNS="$(runs "$(mkrun 7 2026-12-07T10:00:00Z in_progress null)")" \
  expect refuse refuses_in_progress "$main_sha" "did not conclude success"
JOBS='{"jobs":[{"name":"check","conclusion":"success"},{"name":"deploy","conclusion":"skipped"}]}' \
  expect refuse refuses_skipped_deploy "$main_sha" "deploy job"
JOBS='{"jobs":[{"name":"check","conclusion":"success"}]}' \
  expect refuse refuses_missing_deploy_job "$main_sha" "deploy job"
RUNS='{"workflow_runs":[]}' expect refuse refuses_no_run "$main_sha" "no ci.yml push run for $main_sha"

# The newest run decides, whatever the list order: an old success must not mask a new failure.
RUNS="$(runs "$(mkrun 1 2026-12-07T09:00:00Z completed '"success"')" "$(mkrun 2 2026-12-07T11:00:00Z completed '"failure"')")" \
  expect refuse refuses_when_newest_run_failed "$main_sha" "did not conclude success"

# The query filters are not trusted alone: a green run of another event or another commit counts for nothing.
RUNS="$(runs "$(mkrun 7 2026-12-07T10:00:00Z completed '"success"' pull_request)")" \
  expect refuse refuses_pull_request_run "$main_sha" "no ci.yml push run for"
RUNS="$(runs "$(mkrun 7 2026-12-07T10:00:00Z completed '"success"' push "$side_sha")")" \
  expect refuse refuses_run_of_another_commit "$main_sha" "no ci.yml push run for"

# Fail closed: a dead curl, a non-200 and a body that is not JSON all stop the gate.
CURL_FAIL=1 expect refuse refuses_when_curl_fails "$main_sha" "request failed"
CODE=403 expect refuse refuses_non_200 "$main_sha" "HTTP 403"
RUNS='<html>' expect refuse refuses_malformed_json "$main_sha" "malformed"
JOBS='<html>' expect refuse refuses_malformed_jobs_json "$main_sha" "deploy job"

# The token never rides on argv, where `ps` and the stub's log would show it; the query carries
# the filters and a time limit.
: >"$CALLS"
bash "$gate" "$main_sha" >/dev/null
if grep -q "$GITHUB_TOKEN" "$CALLS"; then echo "FAIL token_not_on_argv"; fail=1; else echo "ok token_not_on_argv"; fi
runs_call="$(grep '/runs?' "$CALLS")"
if [[ "$runs_call" == *"head_sha=$main_sha"* && "$runs_call" == *"branch=main"* && "$runs_call" == *"event=push"* && "$runs_call" == *"--max-time 20"* ]]; then
  echo "ok queries_runs_with_filters"; else echo "FAIL queries_runs_with_filters: $runs_call"; fail=1; fi
if grep -q '/jobs?filter=latest' "$CALLS"; then echo "ok jobs_filter_latest"; else echo "FAIL jobs_filter_latest"; fail=1; fi

# With GITHUB_OUTPUT set the result goes to that file and not to stdout.
GITHUB_OUTPUT="$tmp/out" bash "$gate" "$main_sha" >"$tmp/stdout"
if [ "$(cat "$tmp/out")" = "sha=$main_sha" ] && [ ! -s "$tmp/stdout" ]; then echo "ok writes_github_output"
else echo "FAIL writes_github_output"; fail=1; fi

exit "$fail"
