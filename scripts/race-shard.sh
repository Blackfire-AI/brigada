#!/usr/bin/env bash
# race-shard.sh runs one shard of CI's race job: go test -race -count=1
# over a slice of the module. Under -race internal/engine alone outlasts
# the rest of the module, so its tests are dealt across the engine
# shards by measured time: each test weighs the seconds the table
# scripts/race-shard.weights gives it, one -race run's on one host (the
# table's header holds the comparison with CI), or default_weight when
# it names none; the tests go heaviest first and each lands on the shard
# with the least weight so far. The list still comes from `go test
# -list`, so a new test is always dealt, whatever the table knows of it.
# Every other package runs whole in exactly one shard. The last shard
# takes every package no other shard names, so a new package is never
# left out.
# A shard's time is that of its slowest package: internal/runner in core
# and cmd/brigada in cmd each take about as long as their whole shard,
# so splitting those shards by package would not shorten them.
#
#   scripts/race-shard.sh <shard>    run the shard
#   scripts/race-shard.sh --list     print each shard's packages and engine tests
set -euo pipefail

engine_shards=7
shards="engine-1 engine-2 engine-3 engine-4 engine-5 engine-6 engine-7 core cmd rest"

# The weights table sits beside this script, wherever the script is run
# from.
weights="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/race-shard.weights"

# default_weight is what a test the table does not list weighs: the mean
# seconds of the engine's tests the table leaves out, those under 0.5 s
# in the -race run the table comes from.
default_weight=0.22

mod="$(go list -m)"
engine="$mod/internal/engine"
core_re="^${mod}/internal/(store|runner|api)\$"
cmd_re="^${mod}/cmd/brigada\$"
# test_timeout bounds each go test call below in place of go test's
# default 10m, which slow, shared runners outlast. It sits well under
# the race-shard job's timeout-minutes in .github/workflows/ci.yml, so a
# stuck test panics with every goroutine's stack in the log before the
# job is killed.
test_timeout=40m

# engine_tests prints the engine's top-level tests, fuzz targets and
# examples, sorted, one per line.
engine_tests() {
	CGO_ENABLED=1 go test -race -timeout "$test_timeout" -list . "$engine" | grep -E '^(Test|Fuzz|Example)' | LC_ALL=C sort
}

# engine_plan deals the tests engine_tests lists across the engine
# shards and prints `<shard> <test>` for each, shard by shard and each
# shard's tests by name. A test weighs what the table gives it and
# default_weight when the table does not list it. The tests are taken
# heaviest first, equal weights by name, and each goes to the shard with
# the least weight so far, the lower number on a tie; every shard
# computes the same plan from the same list and table.
engine_plan() {
	if [ ! -f "$weights" ]; then
		echo "$weights: weights table not found" >&2
		exit 1
	fi
	engine_tests | awk -v table="$weights" -v fallback="$default_weight" '
		# A table line is a comment, or a name and its seconds.
		BEGIN {
			while ((getline line < table) > 0) {
				if (line ~ /^#/) continue
				if (line !~ /^[A-Za-z_][A-Za-z0-9_]* [0-9]+(\.[0-9]+)?$/) {
					print table ": not a test name and its seconds: " line > "/dev/stderr"
					exit 1
				}
				split(line, field, " ")
				weight[field[1]] = field[2] + 0
			}
			close(table)
		}
		{ printf "%.2f %s\n", ($0 in weight) ? weight[$0] : fallback, $0 }
	' | LC_ALL=C sort -k1,1nr -k2,2 | awk -v k="$engine_shards" '
		{
			best = 1
			for (i = 2; i <= k; i++) if (load[i] < load[best]) best = i
			load[best] += $1
			print best, $2
		}
	' | LC_ALL=C sort -k1,1n -k2,2 | awk '{ print "engine-" $1, $2 }'
}

# engine_summary reads an engine plan and prints the count line of one
# engine shard: its tests and their share of the whole weighted time.
engine_summary() {
	awk -v table="$weights" -v fallback="$default_weight" -v shard="$1" '
		BEGIN {
			while ((getline line < table) > 0) {
				if (line ~ /^#/) continue
				split(line, field, " ")
				weight[field[1]] = field[2] + 0
			}
		}
		NF == 2 {
			w = ($2 in weight) ? weight[$2] : fallback
			total += w
			if ($1 == shard) {
				mine += w
				n++
			}
		}
		END { printf "%d tests (%.1f%% of the weighted time)\n", n, 100 * mine / total }'
}

# packages prints the packages of a non-engine shard.
packages() {
	case "$1" in
	core) go list ./... | grep -E "$core_re" ;;
	cmd) go list ./... | grep -E "$cmd_re" ;;
	rest) go list ./... | grep -vE "$core_re|$cmd_re|^${engine}\$" ;;
	esac
}

run() {
	local shard="$1"
	case "$shard" in
	engine-*)
		local n="${shard#engine-}"
		if ! [ "$n" -ge 1 ] 2>/dev/null || [ "$n" -gt "$engine_shards" ]; then
			echo "unknown shard $shard" >&2
			exit 1
		fi
		local plan tests
		plan="$(engine_plan)"
		tests="$(printf '%s\n' "$plan" | awk -v s="$shard" '$1 == s { print $2 }' | paste -sd'|' -)"
		if [ -z "$tests" ]; then
			echo "shard $shard has no tests" >&2
			exit 1
		fi
		echo "$engine: $(printf '%s\n' "$plan" | engine_summary "$shard")"
		CGO_ENABLED=1 go test -race -count=1 -timeout "$test_timeout" -run "^(${tests})\$" "$engine"
		;;
	core | cmd | rest)
		local pkgs
		pkgs="$(packages "$shard")"
		if [ -z "$pkgs" ]; then
			echo "shard $shard has no packages" >&2
			exit 1
		fi
		echo "$pkgs"
		# shellcheck disable=SC2086
		CGO_ENABLED=1 go test -race -count=1 -timeout "$test_timeout" $pkgs
		;;
	*)
		echo "unknown shard $shard" >&2
		exit 1
		;;
	esac
}

if [ "${1:-}" = "--list" ]; then
	plan="$(engine_plan)"
	for shard in $shards; do
		case "$shard" in
		engine-*) printf '%s\n' "$plan" | awk -v s="$shard" -v p="$engine" '$1 == s { print s, p, $2 }' ;;
		*) packages "$shard" | awk -v p="$shard" '{ print p, $0 }' ;;
		esac
	done
	exit 0
fi

run "${1:?usage: race-shard.sh <shard> | --list}"
