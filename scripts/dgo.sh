#!/usr/bin/env bash
# Run a go command inside the golang container (for machines where native test
# binaries can't run, e.g. Windows Smart App Control). Usage: scripts/dgo.sh test ./...
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd -W 2>/dev/null || pwd)"
IMAGE="${GO_IMAGE:-golang:1.26}"
MSYS_NO_PATHCONV=1 docker run --rm \
  -v "${ROOT}:/src" \
  -v ruvyra-gomod:/go/pkg/mod \
  -v ruvyra-gocache:/root/.cache/go-build \
  -w /src -e CGO_ENABLED="${CGO_ENABLED:-1}" \
  -e RUVYRA_URL -e RUVYRA_API_KEY -e RUVYRA_API_SECRET \
  "${IMAGE}" go "$@"
