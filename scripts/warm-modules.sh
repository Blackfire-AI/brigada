#!/usr/bin/env bash
# warm-modules.sh downloads, before CI's Go steps run, the module cache
# every job needs: the root module's dependencies, which the tests
# compile and go-licenses reads, the go.mod files of the whole module
# graph, which the notices generator's `go list -m -json all` reads,
# and the dependencies of the nested module internal/tools/licenses.
# TestThirdPartyNoticesFresh fails under CI=true when a download does,
# and so does a shard whose cache restore missed a module, so a flaky
# module proxy is retried here instead. Run it from anywhere in the
# checkout.
set -euo pipefail

cd "$(dirname "$0")/.."

attempts=5
delay=10
for ((try = 1; try <= attempts; try++)); do
	# Not `go mod download all`: that adds lines to go.sum.
	if go mod download &&
		go list -m -json all >/dev/null &&
		go -C internal/tools/licenses mod download; then
		exit 0
	fi
	if ((try < attempts)); then
		echo "warm-modules: download failed (try $try of $attempts), retrying in ${delay}s" >&2
		sleep "$delay"
		delay=$((delay * 2))
	fi
done
echo "warm-modules: could not download the Go modules after $attempts tries; check the module proxy (GOPROXY=$(go env GOPROXY))" >&2
exit 1
