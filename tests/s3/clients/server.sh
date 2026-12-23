# Starts an S3 server on 127.0.0.1:9000 and waits until it answers.
#
#   sh server.sh gobag <folder with Gobag's source> <folder for data>
#   sh server.sh rustfs <folder with the rustfs program> <folder for data>
set -e
data=$3
mkdir -p "$data"
log=$data.log
case $1 in
gobag)
  (cd "$2" && exec go run ./internal/s3/cmd/serve -address 127.0.0.1:9000 -folder "$data") >"$log" 2>&1 &
  ;;
rustfs)
  RUSTFS_ACCESS_KEY=$AWS_ACCESS_KEY_ID RUSTFS_SECRET_KEY=$AWS_SECRET_ACCESS_KEY RUSTFS_ADDRESS=127.0.0.1:9000 \
    RUSTFS_CONSOLE_ENABLE=false RUSTFS_SERVER_DOMAINS=localhost:9000 "$2/rustfs" server "$data" >"$log" 2>&1 &
  ;;
esac
server=$!
for _ in $(seq 600); do
  # RustFS says nothing when it listens. An answer of any kind will do.
  if grep -qs '^ready' "$log" || { [ "$1" = rustfs ] && curl -s -o "$data.answer" http://127.0.0.1:9000/; }; then
    exit 0
  fi
  if ! kill -0 "$server" 2>/dev/null; then break; fi
  sleep 0.2
done
echo "The server did not start:"
cat "$log"
exit 1
