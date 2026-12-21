# The project reads its Postgres address from test/config.json, so the port goes there.
set -euo pipefail
node -e '
const fs = require("node:fs")
const config = JSON.parse(fs.readFileSync("test/config.json", "utf8"))
config.port = Number(new URL(process.env.DATABASE_URL).port)
fs.writeFileSync("test/config.json", JSON.stringify(config, null, 2) + "\n")
'
npm run pretest
npx vitest run
