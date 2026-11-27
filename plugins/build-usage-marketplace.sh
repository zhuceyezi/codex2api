#!/bin/sh
set -eu

if [ "$#" -ne 1 ]; then
  printf 'Usage: %s NEW_MARKETPLACE_DIRECTORY\n' "$0" >&2
  exit 2
fi

mkdir "$1"
destination=$(cd "$1" && pwd)
cd "$(dirname "$0")/.."
mkdir -p "$destination/.agents/plugins" "$destination/plugins"
cp -R plugins/codex2api-usage "$destination/plugins/"
plugin="$destination/plugins/codex2api-usage"
mkdir "$plugin/bin"

cat > "$destination/.agents/plugins/marketplace.json" <<'JSON'
{
  "name": "codex2api-local",
  "interface": {"displayName": "Codex2API"},
  "plugins": [
    {
      "name": "codex2api-usage",
      "source": {"source": "local", "path": "./plugins/codex2api-usage"},
      "policy": {"installation": "AVAILABLE"},
      "category": "Productivity"
    }
  ]
}
JSON

for platform in linux windows; do
  extension=
  if [ "$platform" = windows ]; then extension=.exe; fi
  for architecture in amd64 arm64; do
    CGO_ENABLED=0 GOOS="$platform" GOARCH="$architecture" go build -trimpath -ldflags="-s -w" \
      -o "$plugin/bin/reporter-$platform-$architecture$extension" ./cmd/codex-usage-reporter
  done
done
