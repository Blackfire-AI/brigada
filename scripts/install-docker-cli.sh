#!/usr/bin/env bash
# install-docker-cli.sh puts the docker CLI, and no daemon, into a job
# that has a Docker socket but no docker on PATH, as in a job container
# with the host's socket mounted. It downloads the static release CI pins
# (ci.yml's PINNED_DOCKER_CLI_VERSION and PINNED_DOCKER_CLI_SHA256) for
# linux x86_64, verifies the checksum, leaves the binary at <dir>/docker
# and adds <dir> to GITHUB_PATH for the job's later steps. It does
# nothing when docker is already there, or when there is no socket
# (/var/run/docker.sock or DOCKER_HOST) for it to talk to. Debian
# bookworm has no apt package with the CLI alone: docker.io brings the
# daemon.
#
#   scripts/install-docker-cli.sh <dir>
set -euo pipefail

dir="${1:?usage: install-docker-cli.sh <dir>}"
if command -v docker >/dev/null; then
	exit 0
fi
if [ -z "${DOCKER_HOST:-}" ] && [ ! -S /var/run/docker.sock ]; then
	exit 0
fi
version="${PINNED_DOCKER_CLI_VERSION:?}"
sha256="${PINNED_DOCKER_CLI_SHA256:?}"
asset="docker-${version}.tgz"

mkdir -p "$dir"
curl -fsSL --retry 5 --retry-all-errors -o "$dir/$asset" "https://download.docker.com/linux/static/stable/x86_64/$asset"
echo "$sha256  $dir/$asset" | sha256sum -c -
tar -xzf "$dir/$asset" -C "$dir" --strip-components=1 docker/docker
"$dir/docker" --version
echo "$dir" >>"${GITHUB_PATH:?}"
