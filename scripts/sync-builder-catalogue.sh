#!/usr/bin/env bash
# Keep Django's limits and languages around the storefront's full catalogue.
set -euo pipefail
cd "$(dirname "$0")/.."
source_dir=../grooveshop-storefront-ui-node-nuxt/test/fixtures/builder
fixture=testdata/fixtures/django/builder_catalogue_short.json
tmp=$(mktemp "$fixture.XXXXXX")
trap 'rm -f "$tmp"' EXIT
jq -ce --slurpfile design "$source_dir/catalogue/default.json" '
  select(($design | length) == 1 and ($design[0].blocks | length) > 0)
  | .catalogue = $design[0]
' "$fixture" > "$tmp"
cat "$tmp" > "$fixture"
cp "$source_dir/placement-cases.json" testdata/fixtures/storefront/
