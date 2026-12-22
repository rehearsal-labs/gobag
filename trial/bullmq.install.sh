set -euo pipefail
yarn install --ignore-engines --frozen-lockfile --non-interactive
yarn build
