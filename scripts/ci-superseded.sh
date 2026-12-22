#!/usr/bin/env bash
# ci-superseded.sh decides whether a CI run still has work to do. Runs for
# feat/roles queue, so a run can start long after a newer commit became
# the head. It writes the output superseded_by to the file GITHUB_OUTPUT
# names: empty means a full run, otherwise it is the full id of the
# newest head of feat/roles, which replaced this run's commit.
#
# It reads GITHUB_SHA, GITHUB_RUN_ATTEMPT and GITHUB_OUTPUT, and asks the
# checkout's origin for the heads, so the checkout's credentials apply.
# CI_SUPERSEDED_RETRY_DELAY and CI_SUPERSEDED_CALL_TIMEOUT, in seconds,
# replace the wait between tries and the limit of one call; the tests set
# them.
#
# It exits 0 in every case. A fault in finding out, a missing variable
# included, means a full run, so there is no `set -e` here.
set -uo pipefail

# Three calls of 30s, each with 5s more until a hung one is killed, and
# two waits of 5s stay under two minutes.
attempts=3
delay="${CI_SUPERSEDED_RETRY_DELAY:-5}"
call_timeout="${CI_SUPERSEDED_CALL_TIMEOUT:-30}"

# finish writes the output, logs the decision with its reason and ends
# the script. An output that cannot be written stays empty for the jobs
# that read it, which is a full run.
finish() {
	local superseded_by="$1" reason="$2"
	if ! { printf 'superseded_by=%s\n' "$superseded_by" >>"${GITHUB_OUTPUT:-}"; } 2>/dev/null; then
		echo "ci-superseded: full run: cannot write to the file GITHUB_OUTPUT names"
	elif [ -n "$superseded_by" ]; then
		echo "ci-superseded: superseded by $superseded_by: $reason"
	else
		echo "ci-superseded: full run: $reason"
	fi
	exit 0
}

is_commit_id() {
	[[ "$1" =~ ^([0-9a-f]{40}|[0-9a-f]{64})$ ]]
}

# read_heads sets roles and main to the two heads on the remote. It fails
# when the call does, or when either is missing or no full commit id.
read_heads() {
	local answer id ref
	roles=""
	main=""
	answer="$(GIT_TERMINAL_PROMPT=0 timeout -k 5 "$call_timeout" \
		git ls-remote origin refs/heads/feat/roles refs/heads/main)" || return 1
	# ls-remote matches a name by its tail, so the answer may list other
	# refs too: only the exact names count.
	while read -r id ref; do
		case "$ref" in
		refs/heads/feat/roles) roles="$id" ;;
		refs/heads/main) main="$id" ;;
		esac
	done <<<"$answer"
	is_commit_id "$roles" && is_commit_id "$main"
}

sha="${GITHUB_SHA:-}"
attempt="${GITHUB_RUN_ATTEMPT:-}"

# A re-run by hand always tests its commit.
if [ "$attempt" != 1 ]; then
	finish "" "the run attempt is '$attempt', not 1"
fi
if ! is_commit_id "$sha"; then
	finish "" "GITHUB_SHA is '$sha', no full commit id"
fi

cd "$(dirname "$0")/.." || finish "" "cannot enter the checkout"
for ((try = 1; ; try++)); do
	if read_heads; then
		break
	fi
	if ((try == attempts)); then
		finish "" "could not read the heads of feat/roles and main after $attempts tries"
	fi
	echo "ci-superseded: reading the heads failed (try $try of $attempts), retrying in ${delay}s" >&2
	sleep "$delay"
done

if [ "$sha" = "$roles" ]; then
	finish "" "$sha is the head of feat/roles"
fi
# After a merge the sync can put feat/roles on main's own commit, and a
# status is named after workflow, job and event (`ci / build (push)`), not
# after the branch. A skip here would overwrite the result that main's
# deploy waits for.
if [ "$sha" = "$main" ]; then
	finish "" "$sha is the head of main"
fi
finish "$roles" "$sha is no longer the head of feat/roles"
