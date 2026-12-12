#!/bin/sh
# Lists MSCs accepted (merged) in matrix-org/matrix-spec-proposals during one
# month that neither the MSC support page nor the client API conformance audit
# mentions yet, as Markdown.
# Usage: accepted-mscs.sh [YYYY-MM]  (default: the previous month, UTC)
# Exits 0 and prints nothing when there is nothing new to triage.
set -eu

repo_root=$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)
docs="$repo_root/website/src/content/docs"

month=${1:-$(jq -rn 'now | gmtime | .[2] = 1 | .[1] -= 1 | mktime | strftime("%Y-%m")')}
case $month in
[0-9][0-9][0-9][0-9]-0[1-9] | [0-9][0-9][0-9][0-9]-1[0-2]) ;;
*)
  echo "month must be YYYY-MM, got '$month'" >&2
  exit 2
  ;;
esac
last=$(jq -rn --arg m "$month" '$m | strptime("%Y-%m") | .[1] += 1 | .[2] = 0 | mktime | strftime("%Y-%m-%d")')

auth=""
if [ -n "${GITHUB_API_TOKEN:-}" ]; then
  auth="Authorization: Bearer $GITHUB_API_TOKEN"
fi

# An MSC is accepted when its pull request, labelled "proposal", is merged.
query="repo:matrix-org/matrix-spec-proposals+is:pr+is:merged+label:proposal+merged:$month-01..$last"
result=$(curl -sSf ${auth:+-H "$auth"} -H "Accept: application/vnd.github+json" \
  "https://api.github.com/search/issues?q=$query&per_page=100&sort=created&order=asc")

if [ "$(printf '%s' "$result" | jq '.incomplete_results')" = "true" ]; then
  echo "GitHub search returned incomplete results" >&2
  exit 1
fi

new=""
known=""
for n in $(printf '%s' "$result" | jq -r '.items[].number'); do
  if grep -Eq "MSC$n([^0-9]|$)" "$docs/mscs.md" "$docs/development/client-api-conformance.md"; then
    known="$known MSC$n"
  else
    new="$new $n"
  fi
done

[ -n "$new" ] || exit 0

echo "These MSCs were accepted in $month and are not listed in \`website/src/content/docs/mscs.md\` or \`website/src/content/docs/development/client-api-conformance.md\`."
echo "Check each one and implement it, or add it to the MSC support page as not applicable."
echo ""
echo "| MSC | Title | Areas | Merged |"
echo "| --- | --- | --- | --- |"
for n in $new; do
  printf '%s' "$result" | jq -r --argjson n "$n" '
    .items[] | select(.number == $n) |
    "| [MSC\(.number)](\(.html_url)) | \(.title | sub("^MSC[0-9]+: *"; "") | gsub("\\|"; "\\|")) | \([.labels[].name | select(startswith("A-"))] | map(ltrimstr("A-")) | join(", ")) | \(.pull_request.merged_at[0:10]) |"'
done
if [ -n "$known" ]; then
  echo ""
  echo "Already listed in the docs:$(printf '%s' "$known" | sed 's/ /, /g; s/^,//')."
fi
