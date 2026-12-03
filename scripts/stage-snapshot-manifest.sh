#!/usr/bin/env bash
# Copyright (c) HashiCorp, Inc.
# SPDX-License-Identifier: MPL-2.0

# Copies terraform-registry-manifest.json into dist/ under the versioned name
# that the snapshot's SHA256SUMS lists. A real release uploads it from the repo
# root (release.extra_files in .goreleaser.yml); a snapshot never writes it to
# dist/, so without this its checksum file names a file the bundle lacks.
set -euo pipefail

sums=(dist/*_SHA256SUMS)
if [ ! -f "${sums[0]}" ] || [ "${#sums[@]}" -ne 1 ]; then
  echo "expected exactly one dist/*_SHA256SUMS; run a GoReleaser snapshot first" >&2
  exit 1
fi
base=$(basename "${sums[0]}" _SHA256SUMS)
cp terraform-registry-manifest.json "dist/${base}_manifest.json"
(cd dist && shasum -a 256 -c "${base}_SHA256SUMS")
