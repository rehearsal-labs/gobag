#!/usr/bin/env bash
# Use the same files and permissions as the npm archives.
set -euo pipefail
version=$(node -p 'require("./package.json").version')
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
formula=$(sed "s/@VERSION@/$version/g" scripts/gobag.rb.in)
for target in darwin-arm64 linux-arm64 linux-x64; do
  archive=dist/gobag-$target.tar.gz
  tar -czf "$archive" --exclude=package.json --exclude=README.md -C build/npm "$target"
  hash=$(shasum -a 256 "$archive" | cut -d ' ' -f 1)
  formula=${formula//@$target@/$hash}
done
printf '%s\n' "$formula" > dist/gobag.rb
ruby -c dist/gobag.rb
(cd dist && shasum -a 256 *.tgz *.tar.gz gobag.rb > SHA256SUMS)
