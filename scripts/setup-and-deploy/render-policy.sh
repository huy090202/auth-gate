#!/usr/bin/env bash
# Print an IAM policy template with ${STAGE} filled in, as one line of minified JSON.
# Usage: render-policy.sh STAGE FILE   (FILE is a path to a template such as infra/deployer-policy.json)
# Dies on an unknown stage name, a placeholder it does not know, or invalid JSON.
set -euo pipefail

die() { echo "error: $*" >&2; exit 1; }

[ "$#" -eq 2 ] || die "usage: render-policy.sh STAGE FILE"
command -v jq >/dev/null || die "jq is required"
stage="$1" file="$2"
[[ "$stage" =~ ^[a-z][a-z0-9]*$ ]] || die "bad stage name: $stage"
[ -f "$file" ] || die "no such file: $file"

# ${BOUNDARY_SUFFIX} is empty for stg, which keeps the original boundary name, and -<stage> otherwise.
suffix="-$stage"
[ "$stage" != stg ] || suffix=""
rendered="$(sed -e "s/\${STAGE}/$stage/g" -e "s/\${BOUNDARY_SUFFIX}/$suffix/g" "$file")"
# shellcheck disable=SC2016 # the dollar sign is literal: it looks for a leftover placeholder
if grep -q '\${' <<<"$rendered"; then
  die "$file has a placeholder other than \${STAGE} and \${BOUNDARY_SUFFIX}"
fi
jq -c . <<<"$rendered" || die "$file is not valid JSON after rendering"
