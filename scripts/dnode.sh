#!/usr/bin/env bash
# Run a pnpm command for the JS SDKs (sdks/js) inside the node container (for
# machines where native binaries such as esbuild can't run, e.g. Windows Smart
# App Control). The whole repo is mounted so tests can read
# pkg/protocol/testdata. node_modules hold Linux binaries: only use them
# through this script.
#   scripts/dnode.sh install
#   scripts/dnode.sh test
#   scripts/dnode.sh -C packages/client exec tsc --noEmit
# Browser e2e against a running server (Playwright image has Chromium):
#   NODE_IMAGE=mcr.microsoft.com/playwright:v1.65.2-noble RUVYRA_URL=http://<LAN IP>:7880 \
#     scripts/dnode.sh -C packages/client e2e
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd -W 2>/dev/null || pwd)"
IMAGE="${NODE_IMAGE:-node:24}"
TTY=""
[ -t 0 ] && [ -t 1 ] && TTY="-it"
MSYS_NO_PATHCONV=1 docker run --rm $TTY \
  -v "${ROOT}:/src" \
  -v ruvyra-pnpm-store:/pnpm-store \
  -w /src/sdks/js \
  -e COREPACK_ENABLE_DOWNLOAD_PROMPT=0 \
  -e npm_config_store_dir=/pnpm-store -e pnpm_config_store_dir=/pnpm-store \
  -e COREPACK_HOME=/pnpm-store/corepack \
  -e RUVYRA_URL -e RUVYRA_API_KEY -e RUVYRA_API_SECRET \
  ${DNODE_PORTS:-} \
  "${IMAGE}" sh -c '
    # Node 25+ images (e.g. Playwright) no longer bundle corepack.
    command -v corepack >/dev/null 2>&1 || npm install -g --force --silent corepack >/dev/null 2>&1
    corepack enable >/dev/null 2>&1 && pnpm "$@"' pnpm "$@"
