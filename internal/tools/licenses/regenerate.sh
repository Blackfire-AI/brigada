#!/bin/sh

# Regenerates THIRD_PARTY_NOTICES.md at the repository root from the real
# dependency tree of ./cmd/brigada on every platform the release workflow
# builds, using go-licenses v1.6.0. The first
# run may need network to fetch the tool's own modules; afterwards it
# works from the module cache alone. It exits non-zero if any licence is
# not compatible with brigada's Apache-2.0 licence.
#
# The notices carry the licence of the Go toolchain that regenerates
# them, so regenerate with the Go minor CI and release use (go 1.27.5 or later,
# as go.mod and the workflows pin): a toolchain bump must regenerate
# THIRD_PARTY_NOTICES.md in the same change. TestThirdPartyNoticesFresh
# already fails when the text drifts.
#
#     sh internal/tools/licenses/regenerate.sh

set -eu
cd "$(dirname "$0")"
exec go run . > ../../../THIRD_PARTY_NOTICES.md
