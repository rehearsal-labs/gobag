#!/usr/bin/env bash
# Builds build/<platform>: the Gobag binary beside a trimmed Postgres and a Valkey server.
# CI runs this script on each platform, so a local build and a CI build are the same.
set -euo pipefail

postgres_version=18.7.0
# Valkey 9.1 and later find their Lua engine with dlsym on their own executable, which a static
# executable cannot do. Valkey 9.0 links Lua in directly, so its Linux build can be static.
valkey_version=9.0.9
valkey_sha256=4447a73a28212777aaac6509d348fc2dccddb42571e6fe12b2e86b85a347f95c

case "$(uname -s)-$(uname -m)" in
  Darwin-arm64)
    platform=darwin-arm64 zonky=darwin-arm64v8
    postgres_sha256=42b3812af4fd991ba3b06378590069b082a5912c77ee35b54b25800fcfc52af1 ;;
  Linux-x86_64)
    platform=linux-x64 zonky=linux-amd64
    postgres_sha256=10a1954a80519c634b59a9c452c3a4c5ea24c409fa0a65ba28b76f36157edecc ;;
  Linux-aarch64)
    platform=linux-arm64 zonky=linux-arm64v8
    postgres_sha256=762b7e43792918748e1e19c027f3ea2b294e8574c58a110faeef0e239affac0f ;;
  *)
    echo "Gobag builds on macOS on Apple Silicon and on Linux on x64 and ARM64." >&2
    exit 1 ;;
esac

root=$(cd "$(dirname "$0")/.." && pwd)
downloads=$root/build/downloads
final=$root/build/$platform
# The bundle is built beside its place and moved there at the end, so a failed build leaves the
# last good bundle as it was.
out=$final.partial
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
rm -rf "$out"
mkdir -p "$downloads" "$out/postgres/bin" "$out/postgres/lib/postgresql" "$out/licenses/valkey" "$out/licenses/go"

sha256() {
  if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d ' ' -f 1
}

# Downloads are kept between builds and checked against the pinned hash every time.
fetch() {
  local file=$downloads/$3
  if [ ! -f "$file" ]; then
    curl -fsSL --retry 3 -o "$file.partial" "$1"
    mv "$file.partial" "$file"
  fi
  if [ "$(sha256 "$file")" != "$2" ]; then
    echo "$3 does not match its pinned SHA-256. Delete it and run this script again." >&2
    exit 1
  fi
}

# Prints the names of the libraries a binary loads, so only those are kept.
needs() {
  if [ "$platform" = darwin-arm64 ]; then
    otool -l "$1" | awk '/cmd LC_(LOAD|LOAD_WEAK|REEXPORT)_DYLIB/ { getline; getline; print $2 }' | sed -n 's|^@rpath/||p'
  else
    objdump -p "$1" | awk '$1 == "NEEDED" { print $2 }'
  fi
}

fetch "https://repo1.maven.org/maven2/io/zonky/test/postgres/embedded-postgres-binaries-$zonky/$postgres_version/embedded-postgres-binaries-$zonky-$postgres_version.jar" \
  "$postgres_sha256" "postgres-$zonky-$postgres_version.jar"
mkdir "$work/postgres"
unzip -q "$downloads/postgres-$zonky-$postgres_version.jar" -d "$work"
tar -xJf "$work"/postgres-*.txz -C "$work/postgres"
source=$work/postgres
target=$out/postgres

# Gobag runs initdb once for each of its versions and postgres on every run; pg_ctl is not needed.
cp "$source/bin/postgres" "$source/bin/initdb" "$target/bin/"
cp -R "$source/share" "$target/"
# The procedural languages for Perl, Python and Tcl need those runtimes installed on the machine.
for module in "$source"/lib/postgresql/*.so "$source"/lib/postgresql/*.dylib; do
  case $(basename "$module") in
    *plperl* | *plpython* | pltcl* | '*.so' | '*.dylib') ;;
    *) cp "$module" "$target/lib/postgresql/" ;;
  esac
done
rm -f "$target"/share/postgresql/extension/*plperl* "$target"/share/postgresql/extension/*plpython* \
  "$target"/share/postgresql/extension/pltcl*
# The macOS archive lacks the libxslt that the xml2 extension loads, so that extension cannot work there.
if [ "$platform" = darwin-arm64 ]; then
  rm "$target/lib/postgresql/pgxml.dylib" "$target"/share/postgresql/extension/xml2*
fi

# The macOS archive holds universal binaries; the x86_64 half is never run here.
if [ "$platform" = darwin-arm64 ]; then
  thin() { lipo "$1" -thin arm64 -output "$1.thin" && mv "$1.thin" "$1"; }
  for file in "$target"/bin/* "$target"/lib/postgresql/*; do thin "$file"; done
fi

# Copy each library the kept binaries load, under the exact name they load it by. Copies
# replace the archive's symbolic links, because npm leaves symbolic links out of a package.
queue=("$target"/bin/* "$target"/lib/postgresql/*)
while [ ${#queue[@]} -gt 0 ]; do
  file=${queue[0]}
  queue=("${queue[@]:1}")
  # Read first, so a failure to read a binary stops the build instead of leaving a library out.
  names=$(needs "$file")
  for name in $names; do
    if [ -e "$source/lib/$name" ] && [ ! -e "$target/lib/$name" ]; then
      cp -L "$source/lib/$name" "$target/lib/$name"
      if [ "$platform" = darwin-arm64 ]; then thin "$target/lib/$name"; fi
      queue+=("$target/lib/$name")
    fi
  done
done

# libxml2 loads GNU libiconv on macOS. Build that library ourselves and ship
# the exact corresponding source and rebuild instructions with every copy.
if [ "$platform" = darwin-arm64 ]; then
  iconv=libiconv-1.18.tar.gz
  fetch "https://ftp.gnu.org/gnu/libiconv/$iconv" \
    3b08f5f4f9b4eb82f151a7040bfd6fe6c6fb922efe4b1659c66ea933276965e8 "$iconv"
  mkdir "$out/source"
  cp "$downloads/$iconv" "$root/scripts/libiconv.sh" "$out/source/"
  bash "$out/source/libiconv.sh" "$target/lib"
fi

fetch "https://github.com/valkey-io/valkey/archive/refs/tags/$valkey_version.tar.gz" \
  "$valkey_sha256" "valkey-$valkey_version.tar.gz"
tar -xzf "$downloads/valkey-$valkey_version.tar.gz" -C "$work"
valkey=$work/valkey-$valkey_version
if [ "$platform" = darwin-arm64 ]; then
  # Matches the oldest macOS the Postgres build runs on.
  MACOSX_DEPLOYMENT_TARGET=13.0 make -C "$valkey" -j4 BUILD_TLS=no valkey-server >"$work/valkey.log" 2>&1 ||
    { tail -40 "$work/valkey.log" >&2; exit 1; }
else
  # Static, so Valkey runs whatever C library version the machine has.
  make -C "$valkey" -j4 BUILD_TLS=no USE_SYSTEMD=no LDFLAGS=-static valkey-server >"$work/valkey.log" 2>&1 ||
    { tail -40 "$work/valkey.log" >&2; exit 1; }
fi
cp "$valkey/src/valkey-server" "$out/"
strip "$out/valkey-server"

(cd "$root" && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o "$out/gobag" .)

# zonky's archives hold no licence texts, so the repository keeps them for each platform.
cp -R "$root/licenses/postgres-${platform%%-*}" "$out/licenses/postgres"
cp "$valkey/COPYING" "$out/licenses/valkey/valkey.txt"
dependencies="libvalkey/COPYING lua/COPYRIGHT hdr_histogram/LICENSE.txt hdr_histogram/COPYING.txt fpconv/LICENSE.txt"
if [ "$platform" != darwin-arm64 ]; then dependencies="$dependencies jemalloc/COPYING"; fi
for file in $dependencies; do
  name=$(echo "$file" | tr / -)
  cp "$valkey/deps/$file" "$out/licenses/valkey/${name%.txt}.txt"
done
cp "$root/licenses/go.txt" "$out/licenses/go/go.txt"
# The names of the S3 operations come from Amazon's model of S3, which is no Go module.
cp "$root/licenses/s3-model.txt" "$out/licenses/go/s3-model.txt"
(cd "$root" && go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' . | sort -u) |
  while read -r module folder; do
    cp "$folder/LICENSE" "$out/licenses/go/$(echo "$module" | tr / _).txt"
  done

rm -rf "$final"
mv "$out" "$final"
echo "Built $final"
