#!/usr/bin/env bash
# Run every fuzz target for FUZZTIME each (default 30s), in Docker via dgo.sh
# (GO=go runs the local toolchain instead, as CI does).
# Usage: scripts/fuzz.sh [fuzztime] [target-regex]
# Crashers are written to <pkg>/testdata/fuzz/<Target>/ and become regression
# seeds that plain `go test` replays; commit them with the fix.
set -euo pipefail
cd "$(dirname "$0")/.."
TIME="${1:-30s}"
FILTER="${2:-.}"
TARGETS=(
  ./pkg/protocol:FuzzUnmarshalDataPacket
  ./pkg/protocol:FuzzDecodeClientMessage
  ./pkg/protocol:FuzzDecodeServerMessage
  ./pkg/protocol:FuzzDecodeWorkerMessage
  ./pkg/protocol:FuzzDecodeServerWorkerMessage
  ./pkg/auth:FuzzVerify
  ./pkg/auth:FuzzVerifyInternal
  ./pkg/rtc:FuzzHandleClientMessage
  ./pkg/rtc:FuzzRoomData
)
failed=()
for t in "${TARGETS[@]}"; do
  pkg="${t%%:*}" name="${t##*:}"
  [[ "$name" =~ $FILTER ]] || continue
  echo "== $pkg $name ($TIME)"
  ${GO:-scripts/dgo.sh} test "$pkg" -run '^$' -fuzz "^${name}\$" -fuzztime "$TIME" || failed+=("$name")
done
if ((${#failed[@]})); then
  echo "FAILED: ${failed[*]}"
  exit 1
fi
echo "all fuzz targets passed"
