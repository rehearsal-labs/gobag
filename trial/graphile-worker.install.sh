set -euo pipefail
corepack enable
yarn --immutable
yarn prepack
