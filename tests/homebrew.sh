#!/usr/bin/env bash
# Exercise the generated formula on a disposable GitHub runner before the URLs exist.
set -euo pipefail
test "${GITHUB_ACTIONS:-}" = true
export HOMEBREW_NO_AUTO_UPDATE=1 HOMEBREW_NO_INSTALL_CLEANUP=1 HOMEBREW_NO_ANALYTICS=1
brew tap-new --no-git gobag-ci/local
formula=$(brew --repository gobag-ci/local)/Formula/gobag.rb
sed -E "s|https://github.com/rehearsal-labs/gobag/releases/download/v[0-9.]+/|file://$PWD/dist/|g" dist/gobag.rb > "$formula"
brew install --build-from-source gobag-ci/local/gobag
brew test gobag-ci/local/gobag
