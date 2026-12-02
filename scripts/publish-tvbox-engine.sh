#!/bin/bash
# Package the optional MyTV Android source engine (GPL-3.0 xiugou-tv) for
# MyTV's one-click install and upload it to Cloudflare R2:
#   tvbox-engine-<ver>-darwin-arm64.zip   built from source with a jlink JRE
#   tvbox-engine-<ver>-darwin-amd64.zip   the same, with an x86_64 JRE for Intel Macs
#   tvbox-engine-<ver>-windows-amd64.zip  companion/dist + runtime/jre from the
#                                         upstream Windows portable release
#   tvbox-engine-<ver>-source.tar.gz      the matching upstream source
#   tvbox-engine.json                     per-platform url + sha256 (no-cache)
#
# Usage: scripts/publish-tvbox-engine.sh [--version 1.3.0] [--out DIR] [--no-upload]
#        scripts/publish-tvbox-engine.sh --upload-only DIR
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
upstream=${TVBOX_ENGINE_UPSTREAM:-margbug01/xiugou-tv}
win_runtime_repo=${TVBOX_ENGINE_WIN_RUNTIME_REPO:-qfw66/xiugou-tv}
win_runtime_tag=${TVBOX_ENGINE_WIN_RUNTIME_TAG:-v1.3.0}
version=1.3.1
upload=1
out=
upload_only=
bucket=${R2_BUCKET:-almago-releases}
prefix=${R2_PREFIX:-mydouyin}
public_url=${R2_PUBLIC_URL:-https://dl.imclawd.tech/mydouyin}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --version) version=$2; shift 2 ;;
    --upstream) upstream=$2; shift 2 ;;
    --win-runtime-tag) win_runtime_tag=$2; shift 2 ;;
    --out) out=$2; shift 2 ;;
    --no-upload) upload=0; shift ;;
    --upload-only) upload_only=$2; shift 2 ;;
    -h|--help) sed -n 2,12p "$0"; exit 0 ;;
    *) echo "unknown option: $1" >&2; exit 1 ;;
  esac
done
tag=v$version

put() { # file cache-control content-type
  echo "R2 uploading $(basename "$1")"
  wrangler r2 object put "$bucket/$prefix/$(basename "$1")" --remote --file "$1" --cache-control "$2" --content-type "$3" >/dev/null
}
upload_dir() { # packages first, so the manifest never points at a missing file
  for f in "$1"/tvbox-engine-*.zip; do put "$f" "public, max-age=31536000, immutable" application/zip; done
  for f in "$1"/tvbox-engine-*-source.tar.gz; do put "$f" "public, max-age=31536000, immutable" application/gzip; done
  put "$1/tvbox-engine.json" no-cache application/json
  echo "Done: $public_url/tvbox-engine.json"
}
if [[ -n $upload_only ]]; then
  upload_dir "$upload_only"
  exit 0
fi

work=$(mktemp -d "${TMPDIR:-/tmp}/mydouyin-tvbox-publish.XXXXXX")
trap 'rm -rf "$work"' EXIT
out=${out:-$work/out}
mkdir -p "$out"

commit=$(git ls-remote "https://github.com/$upstream.git" "refs/tags/$tag" | cut -f1)
[[ -n $commit ]] || { echo "tag $tag not found in $upstream" >&2; exit 1; }
cat > "$work/SOURCE.txt" <<EOF
MyTV Android source engine, built from $upstream $tag (GPL-3.0).
Upstream: https://github.com/$upstream/tree/$commit
Source:   $public_url/tvbox-engine-$version-source.tar.gz
EOF

echo "==> Source tarball"
src_tgz=$out/tvbox-engine-$version-source.tar.gz
curl -fsSL "https://github.com/$upstream/archive/$commit.tar.gz" -o "$src_tgz"
mkdir -p "$work/legal"
tar -xzf "$src_tgz" -C "$work/legal" --strip-components 1 '*/LICENSE' '*/THIRD_PARTY_LICENSES.md'

echo "==> macOS arm64: building from source"
mac=$out/tvbox-engine-$version-darwin-arm64.zip
"$repo/scripts/build-tvbox-engine.sh" --repo "https://github.com/$upstream.git" --ref "$tag" --bundle-jre --out-dir "$work/built" --zip "$mac"
(cd "$work" && zip -q "$mac" SOURCE.txt)

echo "==> macOS x64: building from source with an x86_64 JRE"
macx=$out/tvbox-engine-$version-darwin-amd64.zip
"$repo/scripts/build-tvbox-engine.sh" --repo "https://github.com/$upstream.git" --ref "$tag" --bundle-jre --jre-arch x64 --zip "$macx"
(cd "$work" && zip -q "$macx" SOURCE.txt)

echo "==> Windows x64: combining upstream runtime ($win_runtime_repo $win_runtime_tag) with newly built companion-service.jar"
gh release download "$win_runtime_tag" -R "$win_runtime_repo" -p "*windows-x64-*portable.zip" -D "$work"
mkdir -p "$work/win" "$work/winpkg"
unzip -q "$work"/*portable.zip 'companion/dist/*' 'runtime/jre/*' -d "$work/win"
cp -R "$work/win/companion/dist/." "$work/winpkg/"
cp -R "$work/win/runtime/jre" "$work/winpkg/jre"
cp "$work/built/companion-service.jar" "$work/winpkg/companion-service.jar"
cp "$work/SOURCE.txt" "$work/legal/LICENSE" "$work/legal/THIRD_PARTY_LICENSES.md" "$work/winpkg/"
[[ -f $work/winpkg/companion-service.jar && -f $work/winpkg/jre/bin/javaw.exe ]] || { echo "unexpected upstream layout" >&2; exit 1; }
(cd "$work/winpkg" && zip -qr "$out/tvbox-engine-$version-windows-amd64.zip" .)

sha() { shasum -a 256 "$1" | cut -d' ' -f1; }
python3 - "$out" "$version" "$public_url" "$(sha "$mac")" "$(sha "$macx")" "$(sha "$out/tvbox-engine-$version-windows-amd64.zip")" > "$out/tvbox-engine.json" <<'PY'
import json, sys
out, ver, base, mac, macx, win = sys.argv[1:]
pkg = lambda plat, s: {"url": f"{base}/tvbox-engine-{ver}-{plat}.zip", "sha256": s}
json.dump({"version": ver, "packages": {"darwin-arm64": pkg("darwin-arm64", mac), "darwin-amd64": pkg("darwin-amd64", macx), "windows-amd64": pkg("windows-amd64", win)}}, sys.stdout, indent=2)
PY
ls -lh "$out"
cat "$out/tvbox-engine.json"

if [[ $upload -eq 1 ]]; then
  upload_dir "$out"
fi
