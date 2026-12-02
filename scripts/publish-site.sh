#!/bin/bash
# Deploys docs/ to Cloudflare Pages (https://mydouyin.pages.dev), with the
# page's version (download links, release tag, softwareVersion) stamped to
# the release being published, so the site never lags a release.
set -euo pipefail

repo=${MYDOUYIN_REPO:-$(cd "$(dirname "$0")/.." && pwd)}
project=${PAGES_PROJECT:-mydouyin}
site_url=${PAGES_URL:-https://mydouyin.pages.dev}

die() { printf 'publish-site: %s\n' "$*" >&2; exit 1; }

version=${1:-$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["version"])' "$repo/mygo.json")}
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "bad version: $version"
command -v wrangler >/dev/null 2>&1 || die "wrangler not found (install via brew install cloudflare-wrangler)"

stage=$(mktemp -d "${TMPDIR:-/tmp}/mydouyin-site.XXXXXX")
trap 'rm -rf "$stage"' EXIT
cp -R "$repo/docs/." "$stage/"

# The version docs/index.html was last written for, as its softwareVersion says.
old=$(sed -n 's/.*"softwareVersion": "\([0-9.]*\)".*/\1/p' "$stage/index.html" | head -n 1)
[[ -n $old ]] || die "softwareVersion not found in docs/index.html"
if [[ $old != "$version" ]]; then
  sed -i '' "s/${old//./\\.}/${version}/g" "$stage/index.html"
fi
grep -q "\"softwareVersion\": \"$version\"" "$stage/index.html" || die "stamping $version failed"

printf 'Deploying site %s (v%s, was v%s) to Pages project %s\n' "$site_url" "$version" "$old" "$project"
wrangler pages deploy "$stage" --project-name "$project" --branch main --commit-dirty=true

live=$(curl -fsS -H 'Cache-Control: no-cache' "$site_url/?v=$version" | sed -n 's/.*"softwareVersion": "\([0-9.]*\)".*/\1/p' | head -n 1 || true)
[[ $live == "$version" ]] || die "site still reports v${live:-?} after deploy"
printf 'Site live at %s (v%s)\n' "$site_url" "$live"
