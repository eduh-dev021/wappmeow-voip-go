#!/usr/bin/env bash
# Builds libwago (the Go engine) as a c-shared library for the current
# platform into prebuilds/. Requires Go >= 1.23 and a C compiler.
set -euo pipefail
cd "$(dirname "$0")/.."

EXT="so"
NAME="libwago"
case "$(uname -s)" in
    Darwin*) EXT="dylib" ;;
    MINGW*|CYGWIN*) EXT="dll"; NAME="wago" ;;
esac

ARCH="$(uname -m)"
case "$ARCH" in
    x86_64|amd64) ARCH="x64" ;;
    aarch64|arm64) ARCH="arm64" ;;
esac

OUT="prebuilds/$(uname -s | tr '[:upper:]' '[:lower:]')-$ARCH"
mkdir -p "$OUT"
CGO_ENABLED=1 go build -buildmode=c-shared -o "$OUT/$NAME.$EXT" .
echo "built $OUT/$NAME.$EXT"
