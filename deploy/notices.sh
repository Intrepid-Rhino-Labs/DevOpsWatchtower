#!/usr/bin/env bash
# Collects the licence and NOTICE files of everything built into the binaries, for the release tarballs:
#   deploy/notices.sh <dir>
# <dir>/go holds those of the Go modules linked into watchtower and watchtower-agent (go-licenses), and
# <dir>/web those of the npm packages bundled into the embedded dashboard (web/dist). Apache-2.0 asks that a
# dependency's NOTICE travels with binaries built from it (Prometheus has one).
set -euo pipefail
cd "$(dirname "$0")/.."
out="${1:?usage: deploy/notices.sh <dir>}"
licenses="${GO_LICENSES:-$(go env GOPATH)/bin/go-licenses}"
[ -x "$licenses" ] || { echo "notices: needs go-licenses (go install github.com/google/go-licenses/v2@latest)" >&2; exit 1; }

rm -rf "$out"
mkdir -p "$out/web"
"$licenses" save ./cmd/watchtower ./cmd/watchtower-agent --save_path "$out/go" --ignore github.com/Intrepid-Rhino-Labs/DevOpsWatchtower 2>/dev/null
# The license checker can refuse a module whose licence it can't classify; any such module stops the release.
"$licenses" check ./cmd/watchtower ./cmd/watchtower-agent --ignore github.com/Intrepid-Rhino-Labs/DevOpsWatchtower \
  --allowed_licenses=Apache-2.0,BSD-2-Clause,BSD-3-Clause,MIT,ISC

# The dashboard's runtime packages, as npm resolves them (devDependencies only build it and don't ship).
(cd web && npm ls --omit=dev --all --parseable) | grep '/node_modules/' | while read -r dir; do
  name="${dir##*/node_modules/}"
  found=0
  for f in "$dir"/LICEN[CS]E* "$dir"/NOTICE*; do
    [ -f "$f" ] || continue
    mkdir -p "$out/web/$name"
    cp "$f" "$out/web/$name/"
    found=1
  done
  if [ "$found" = 0 ]; then
    # Some packages (e.g. @vue/devtools-api) ship only the licence field of package.json.
    lic="$(node -p "const p=require('$dir/package.json'); [p.name, p.version, p.license, p.author && (p.author.name || p.author)].filter(Boolean).join(' | ')")"
    case "$lic" in *"| MIT"*|*"| ISC"*|*"| Apache-2.0"*|*"| BSD-"*) ;; *) echo "notices: no licence file in $dir ($lic)" >&2; exit 1 ;; esac
    mkdir -p "$out/web/$name"
    printf '%s\n\nThe package ships no licence file; this is the licence its package.json declares.\n' "$lic" > "$out/web/$name/LICENSE.txt"
  fi
done
echo "notices: $(find "$out" -type f | wc -l | tr -d ' ') files in $out"
