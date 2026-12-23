# Puts the last release of mc for Linux x64 into bin/. The project is archived and min.io no longer serves it.
set -e
mkdir -p bin
curl -fsSL --retry 5 --retry-all-errors -o bin/mc https://github.com/minio/mc/releases/download/RELEASE.2025-08-13T08-35-41Z/mc.linux-amd64.RELEASE.2025-08-13T08-35-41Z
echo '01f866e9c5f9b87c2b09116fa5d7c06695b106242d829a8bb32990c00312e891  bin/mc' | sha256sum --check --quiet
chmod +x bin/mc
