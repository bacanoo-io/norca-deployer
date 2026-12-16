#!/usr/bin/env bash
# Runs the end-to-end tests of the platform workbook (tree_watch_e2e_test.go,
# tree_large_e2e_test.go) in a container: an agent built from a Norca
# checkout (norca agent -dev, no ACLs) and the tests of this checkout
# against it. Each test gets an agent of its own: a platform is one workbook,
# and two workbooks on one agent would share the stack workbook-cluster.
#
#   internal/e2e/tree-watch.sh /path/to/norca [image]
#
# The image needs Go and git (default golang:1.27-bookworm). The Go module
# and build caches are kept in the volumes norca-gomod and
# norca-gobuild-bookworm. WORKBOOK_E2E_CPUS bounds the container (default 8);
# WORKBOOK_E2E_RUN names the tests, separated by "|" (default TestTreeWatch;
# TestLargeNamespace measures a large namespace, sized by NORCA_E2E_JOBS
# and NORCA_E2E_VARIABLES).
set -euo pipefail

norca_src=${1:?the path of a Norca checkout}
image=${2:-golang:1.27-bookworm}
here=$(cd "$(dirname "$0")/../.." && pwd)

MSYS_NO_PATHCONV=1 docker run --rm --cpus "${WORKBOOK_E2E_CPUS:-8}" \
  -v norca-gomod:/go/pkg/mod -v norca-gobuild-bookworm:/root/.cache/go-build \
  -v "$norca_src":/norca:ro -v "$here":/src -w /src \
  -e GOFLAGS=-buildvcs=false -e WORKBOOK_E2E_RUN="${WORKBOOK_E2E_RUN:-TestTreeWatch}" \
  -e NORCA_E2E_JOBS -e NORCA_E2E_VARIABLES "$image" bash -c '
set -euo pipefail
(cd /norca/norca && go build -o /tmp/bin/norca .)
status=0
IFS="|" read -ra tests <<< "$WORKBOOK_E2E_RUN"
for test in "${tests[@]}"; do
  rm -rf /tmp/agent && mkdir -p /tmp/agent
  /tmp/bin/norca agent -dev -bind 127.0.0.1 -data-dir /tmp/agent >/tmp/agent.log 2>&1 &
  agent=$!
  for _ in $(seq 60); do
    curl -sf http://127.0.0.1:4646/v1/agent/self >/dev/null && break
    sleep 1
  done
  curl -sf http://127.0.0.1:4646/v1/agent/self >/dev/null || { tail -50 /tmp/agent.log; exit 1; }
  if ! NORCA_E2E_WORKBOOK=1 NORCA_ADDR=http://127.0.0.1:4646 go test -tags e2e -count=1 -v -timeout 15m -run "^${test}\$" ./internal/e2e/; then
    echo "--- agent log of ${test} (tail)"; tail -80 /tmp/agent.log
    status=1
  fi
  kill "$agent"; wait "$agent" 2>/dev/null || true
done
exit $status
'
