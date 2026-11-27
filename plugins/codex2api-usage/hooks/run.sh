#!/bin/sh
set -eu

case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) printf 'Unsupported Linux architecture\n' >&2; exit 1 ;;
esac

exec "$PLUGIN_ROOT/bin/reporter-linux-$arch" "$1"
