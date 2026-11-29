#!/usr/bin/env bash
# Runs TestTreeWatch (tree_watch_e2e_test.go) in a container: an agent
# built from a Norca checkout (norca agent -dev, no ACLs) and the test of
# this checkout against it.
#
#   internal/e2e/tree-watch.sh /path/to/norca [image]
#
# The image needs Go and git (default golang:1.27-bookworm). The Go module
# and build caches are kept in the volumes norca-gomod and
# norca-gobuild-bookworm. TREE_E2E_CPUS bounds the container (default 8);
# TREE_E2E_RUN picks the tests (default TestTreeWatch; TestLargeNamespace
# measures a large namespace, sized by NORCA_E2E_JOBS and
# NORCA_E2E_VARIABLES).
set -euo pipefail

norca_src=${1:?the path of a Norca checkout}
image=${2:-golang:1.27-bookworm}
here=$(cd "$(dirname "$0")/../.." && pwd)

MSYS_NO_PATHCONV=1 docker run --rm --cpus "${TREE_E2E_CPUS:-8}" \
  -v norca-gomod:/go/pkg/mod -v norca-gobuild-bookworm:/root/.cache/go-build \
  -v "$norca_src":/norca:ro -v "$here":/src -w /src \
  -e GOFLAGS=-buildvcs=false -e TREE_E2E_RUN="${TREE_E2E_RUN:-TestTreeWatch}"   -e NORCA_E2E_JOBS -e NORCA_E2E_VARIABLES "$image" bash -c '
set -euo pipefail
(cd /norca/norca && go build -o /tmp/bin/norca .)
/tmp/bin/norca agent -dev -bind 127.0.0.1 >/tmp/agent.log 2>&1 &
for _ in $(seq 60); do
  curl -sf http://127.0.0.1:4646/v1/agent/self >/dev/null && break
  sleep 1
done
curl -sf http://127.0.0.1:4646/v1/agent/self >/dev/null || { tail -50 /tmp/agent.log; exit 1; }
NORCA_E2E_TREE=1 NORCA_ADDR=http://127.0.0.1:4646 go test -tags e2e -count=1 -v -timeout 15m -run "${TREE_E2E_RUN:-TestTreeWatch}" ./internal/e2e/ \
  || { echo "--- agent log (tail)"; tail -80 /tmp/agent.log; exit 1; }
'
