#!/usr/bin/env bash
# Rebuild the replaceable GNU libiconv library for macOS on Apple Silicon.
# From the source directory run: bash libiconv.sh ../postgres/lib
set -euo pipefail
destination=$(cd "${1:?Pass the destination library directory}" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
tar -xzf "$(dirname "$0")/libiconv-1.18.tar.gz" -C "$work"
cd "$work/libiconv-1.18"
export MACOSX_DEPLOYMENT_TARGET=13.0
./configure --disable-static --disable-nls --prefix=/usr/local --quiet
make -s -C lib -j4
library=lib/.libs/libiconv.2.dylib
install_name_tool -id @rpath/libiconv.2.dylib "$library"
codesign --force --sign - "$library"
cp "$library" "$destination/libiconv.2.dylib"
