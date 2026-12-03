#!/usr/bin/env bash
# Regenerates internal/alerts/testdata/firebird from a firebird checkout.
# Usage: tools/alert-fixtures/run.sh <path to firebird checkout>
# See README.md. Never run by go test or CI.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
firebird="$(cd "${1:?usage: run.sh <path to firebird checkout>}" && pwd)"
out="$repo/internal/alerts/testdata/firebird"
target="$firebird/src/screens/AlertCreate/tfParity.fixtures.test.tsx"

if [ -e "$target" ]; then
  echo "refusing to overwrite $target" >&2
  exit 1
fi
if [ -d /opt/homebrew/opt/node@22/bin ]; then
  export PATH="/opt/homebrew/opt/node@22/bin:$PATH"
fi
node --version | grep -q '^v22\.' || { echo "node 22 is required (found $(node --version))" >&2; exit 1; }

# Generated into a temporary directory; the fixture set is replaced only
# after vitest succeeds, so a renamed or removed case leaves no stale file.
# The generator lives in firebird only for the run.
tmp="$(mktemp -d)"
trap 'rm -f "$target"; rm -rf "$tmp"' EXIT
cp "$here/tfParity.fixtures.test.tsx" "$target"
(cd "$firebird" && TF_ALERT_FIXTURES_OUT="$tmp" npx vitest run src/screens/AlertCreate/tfParity.fixtures.test.tsx)
ls "$tmp"/*.json >/dev/null 2>&1 || { echo "vitest wrote no fixtures" >&2; exit 1; }
mkdir -p "$out"
rm -f "$out"/*.json
mv "$tmp"/*.json "$out"/

commit="$(git -C "$firebird" rev-parse HEAD)"
dirty=""
if [ -n "$(git -C "$firebird" status --porcelain --untracked-files=no)" ]; then
  dirty=" (with uncommitted changes)"
fi
echo "$commit$dirty" > "$out/FIREBIRD_COMMIT"
echo "fixtures written to $out from firebird $commit$dirty"
