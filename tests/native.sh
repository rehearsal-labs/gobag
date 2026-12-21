#!/usr/bin/env bash
set -euo pipefail
target=$(node -p 'process.platform + "-" + process.arch')
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
mkdir "$scratch/bin" "$scratch/libexec" "$scratch/home"
export TMPDIR=$scratch XDG_CACHE_HOME=$scratch/home
export GOPATH="$(go env GOPATH)"
export HOME=$scratch/home
tar -xzf "dist/gobag-$target.tar.gz" --strip-components=1 -C "$scratch/libexec"
ln -s ../libexec/gobag "$scratch/bin/gobag"
"$scratch/bin/gobag" demo
if [ "$target" = darwin-arm64 ]; then
  (cd "$scratch/libexec/source" && echo "3b08f5f4f9b4eb82f151a7040bfd6fe6c6fb922efe4b1659c66ea933276965e8  libiconv-1.18.tar.gz" | shasum -a 256 -c -)
  codesign --verify "$scratch/libexec/postgres/lib/libiconv.2.dylib"
fi
bash tests/upstream.sh "$scratch/bin/gobag"
