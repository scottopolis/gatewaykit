#!/usr/bin/env bash
# Fails if any commit in the range changes both the spec and anything else.
# Spec changes must land in their own commit, so the agent that writes code
# can never adjust a spec to make its own work pass.
#
#   scripts/check-spec-commits.sh <base> <head>
set -euo pipefail
base=$1 head=$2
bad=0
for c in $(git rev-list "$base..$head"); do
	files=$(git diff-tree --no-commit-id --name-only -r "$c")
	if echo "$files" | grep -q '^spec/' && echo "$files" | grep -qv '^spec/'; then
		echo "FAIL $(git log --oneline -1 "$c"): changes spec/ and other files in one commit"
		bad=1
	fi
done
[ "$bad" -eq 0 ] && echo "PASS spec changes are in spec-only commits"
exit "$bad"
