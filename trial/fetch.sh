# Fetches one commit of a public project. Usage: fetch.sh <owner/name> <commit> <folder>
set -euo pipefail
git init -q "$3"
git -C "$3" fetch -q --depth 1 "https://github.com/$1" "$2"
git -C "$3" checkout -q FETCH_HEAD
echo "$1 at $(git -C "$3" rev-parse HEAD)"
