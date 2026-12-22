#!/usr/bin/env bash

# Runs the same Go checks as CI for every module listed in go.work:
# formatting, go vet, and the tests with the race detector.
#
# The PostgreSQL integration tests run only when QORVI_TEST_POSTGRES_URL is set.

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

if [[ "${1:-}" == "--help" ]]; then
  cat <<'USAGE'
Usage: ./scripts/go-check.sh

Checks gofmt, then runs go vet and go test -race in every Go module of the workspace.
Set QORVI_TEST_POSTGRES_URL to include the PostgreSQL integration tests.
USAGE
  exit 0
fi

echo "==> gofmt"
unformatted="$(gofmt -l apps packages)"
if [[ -n "$unformatted" ]]; then
  echo "These files need gofmt (run: corepack pnpm go:fmt):"
  echo "$unformatted"
  exit 1
fi

if [[ -z "${QORVI_TEST_POSTGRES_URL:-}" ]]; then
  echo "note: QORVI_TEST_POSTGRES_URL is not set, PostgreSQL integration tests will be skipped"
fi

# go.work is the list of modules; a module added there is picked up here.
while IFS= read -r module_dir; do
  echo "==> ${module_dir#"$ROOT_DIR"/}"
  (
    cd "$module_dir"
    go vet ./...
    go test -race -count=1 ./...
  )
done < <(go list -m -f '{{.Dir}}')

echo "==> all Go checks passed"
