#!/usr/bin/env bash
# vendor-xterm.sh
#
# Imports the prebuilt xterm.js files that the control panel's browser
# shell embeds (Issue #167, docs/adr/0032-browser-shell.md) into
# internal/panel/assets/vendor/xterm/. nakama has no npm build step
# (ADR 0031 decision 8): the files are copied verbatim from the
# packages' npm tarballs, whose sha512 integrity is checked against the
# npm registry before anything is copied.
#
# Usage:
#   scripts/vendor-xterm.sh
#
# To update, change the versions below, run the script, review the
# diff, check the shell page (go test ./internal/panel/ and a real
# browser), and regenerate THIRD-PARTY-NOTICES
# (go run ./tools/gen-third-party-notices).

set -euo pipefail

# package@version pairs. The ES module build (lib/*.mjs) of each package
# is copied; xterm itself also brings its stylesheet.
PACKAGES=(
  "@xterm/xterm@6.0.0"
  "@xterm/addon-fit@0.11.0"
  "@xterm/addon-unicode11@0.9.0"
  "@xterm/addon-web-links@0.12.0"
)

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEST="${ROOT}/internal/panel/assets/vendor/xterm"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

rm -rf "${DEST}"
mkdir -p "${DEST}"

# MANIFEST lists "<package> <version> <license file>" per line for
# tools/gen-third-party-notices, which reproduces each license in
# THIRD-PARTY-NOTICES.
manifest="${WORK}/MANIFEST"
: >"${manifest}"

pinned="${WORK}/PINNED.md"
cat >"${pinned}" <<'EOF'
# Vendored xterm.js

The browser shell of the control panel (Issue #167, ADR 0032) draws the
terminal with xterm.js. These files are copied verbatim from the npm
tarballs listed below by `scripts/vendor-xterm.sh`, after checking each
tarball's sha512 integrity against the npm registry. Do not edit them;
change the versions in the script and run it again. Source maps are not
copied (the `sourceMappingURL` comments therefore name missing files,
which only matters with the browser's developer tools open).

All packages are under the MIT License (see the LICENSE-* files and
THIRD-PARTY-NOTICES).

| Package | Version | Files | Integrity |
| --- | --- | --- | --- |
EOF

for spec in "${PACKAGES[@]}"; do
  name="${spec%@*}"
  version="${spec##*@}"
  short="${name#@xterm/}"
  meta="${WORK}/${short}.json"
  curl -fsSL "https://registry.npmjs.org/${name}/${version}" -o "${meta}"
  read -r tarball integrity license < <(python3 -c '
import json, sys
d = json.load(open(sys.argv[1]))
print(d["dist"]["tarball"], d["dist"]["integrity"], d.get("license", ""))
' "${meta}")
  if [[ "${license}" != "MIT" ]]; then
    echo "error: ${spec} is licensed ${license:-<none>}, not MIT; review before vendoring" >&2
    exit 1
  fi
  tgz="${WORK}/${short}.tgz"
  curl -fsSL "${tarball}" -o "${tgz}"
  got="sha512-$(openssl dgst -sha512 -binary "${tgz}" | base64 -w0)"
  if [[ "${got}" != "${integrity}" ]]; then
    echo "error: ${spec}: integrity mismatch (registry ${integrity}, download ${got})" >&2
    exit 1
  fi
  mkdir -p "${WORK}/${short}"
  tar -xzf "${tgz}" -C "${WORK}/${short}"
  pkg="${WORK}/${short}/package"
  files=()
  for f in "${pkg}"/lib/*.mjs; do
    cp "${f}" "${DEST}/"
    files+=("$(basename "${f}")")
  done
  if [[ "${short}" == "xterm" ]]; then
    cp "${pkg}/css/xterm.css" "${DEST}/"
    files+=("xterm.css")
  fi
  cp "${pkg}/LICENSE" "${DEST}/LICENSE-${short}"
  echo "${name} ${version} LICENSE-${short}" >>"${manifest}"
  echo "| \`${name}\` | ${version} | $(printf '`%s` ' "${files[@]}")| \`${integrity}\` |" >>"${pinned}"
  echo ">> ${spec}: ${files[*]}"
done

cp "${pinned}" "${DEST}/PINNED.md"
cp "${manifest}" "${DEST}/MANIFEST"
echo ">> done: ${DEST}"
