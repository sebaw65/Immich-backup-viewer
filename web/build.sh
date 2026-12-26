#!/usr/bin/env bash
# Downloads the matching Immich release, makes its web app read-only and builds it into web/dist.
# Needs git, Node 24+ and pnpm.
set -euo pipefail
cd "$(dirname "$0")/.."
version=v4.0.1
src=${IMMICH_SRC:-.immich}
[ -d "$src/.git" ] || git clone --quiet --depth 1 --branch "$version" https://github.com/immich-app/immich.git "$src"
git -C "$src" checkout --quiet --force "$version" -- web
rm -f "$src/web/src/lib/utils/read-only.ts" "$src"/web/src/viewer-*.svg
node web/patch.mjs "$src"
(
  cd "$src"
  pnpm --config.engine-strict=false --filter immich-web --filter @immich/sdk --filter immich-i18n install --frozen-lockfile
  pnpm --config.engine-strict=false --filter @immich/sdk build
  pnpm --config.engine-strict=false --filter immich-web build
)
rm -rf web/dist
cp -r "$src/web/build" web/dist
# keep one copy of each file: gzipped when that exists (every browser accepts it), plain otherwise
find web/dist -name '*.br' -delete
find web/dist -name '*.gz' | while read -r f; do [ "$f" = web/dist/index.html.gz ] && rm "$f" || rm -f "${f%.gz}"; done
if find web/dist -name '*.js.gz' -exec zcat {} + | grep -q '/api/futo-backups'; then
  echo "FUTO Backups is still in the interface" >&2
  exit 1
fi
if find web/dist -name '*.svg*' -o -name '*.js.gz' | xargs zcat -f | grep -qi 'fa2921'; then # the red petal
  echo "The Immich logo is still in the interface" >&2
  exit 1
fi
node web/notices.mjs "$src" > web/dist/licenses.txt
du -sh web/dist
