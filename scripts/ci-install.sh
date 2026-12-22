#!/usr/bin/env bash
# ci-install.sh installs, with apt-get, each named tool that is not on
# PATH; the package has the tool's name. A tool already there is left
# alone, so on a GitHub-hosted runner this does nothing. apt-get runs
# under sudo only when the job is not root and sudo exists. The update
# comes first because a container image may ship with empty apt lists.
#
#   scripts/ci-install.sh <tool>...
set -euo pipefail

sudo=()
if [ "$(id -u)" -ne 0 ] && command -v sudo >/dev/null; then
	sudo=(sudo)
fi

for tool in "$@"; do
	if command -v "$tool" >/dev/null; then
		continue
	fi
	"${sudo[@]}" apt-get update
	"${sudo[@]}" apt-get install -y --no-install-recommends "$tool"
done
