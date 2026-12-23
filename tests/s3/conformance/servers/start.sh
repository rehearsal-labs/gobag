#!/usr/bin/env bash
# Downloads a server whose departures from AWS are known and starts it on 127.0.0.1:9000, on Linux x64.
# Its key pair is judgeaccess and judgesecretkey. Usage: start.sh rustfs|seaweedfs FOLDER
set -euo pipefail
name=$1 folder=$2
export JUDGE_ACCESS_KEY=judgeaccess JUDGE_SECRET_KEY=judgesecretkey
mkdir -p "$folder/data"
cd "$folder"

download() { # address, sha256
  curl -sfL --retry 3 -o archive "$1"
  echo "$2  archive" | sha256sum -c -
}

case $name in
  rustfs)
    download https://github.com/rustfs/rustfs/releases/download/1.1.0/rustfs-linux-x86_64-gnu-v1.1.0.zip \
      09ff3c593fea638645f071605716335203fc10c4fa6ee7b3855dc3be14819068
    unzip -q archive
    chmod +x rustfs
    # RustFS encrypts with keys of the server only when it has a master key. This one is from its own tests.
    export RUSTFS_ACCESS_KEY=$JUDGE_ACCESS_KEY RUSTFS_SECRET_KEY=$JUDGE_SECRET_KEY
    export RUSTFS_SSE_S3_MASTER_KEY=MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=
    nohup ./rustfs server --address 127.0.0.1:9000 "$folder/data" > server.log 2>&1 &
    ;;
  seaweedfs)
    download https://github.com/seaweedfs/seaweedfs/releases/download/4.59/linux_amd64.tar.gz \
      6d4d63ecde9772b34aea4a23d159179dab050ad5d0163d2718d619c88728d8ab
    tar -xzf archive
    AWS_ACCESS_KEY_ID=$JUDGE_ACCESS_KEY AWS_SECRET_ACCESS_KEY=$JUDGE_SECRET_KEY \
      nohup ./weed mini -dir="$folder/data" -ip=127.0.0.1 -ip.bind=127.0.0.1 -s3.port=9000 > server.log 2>&1 &
    ;;
  *)
    echo "unknown server $name" >&2
    exit 2
    ;;
esac
rm archive

# An answer to a signed request, because SeaweedFS listens before it can store anything.
for _ in $(seq 60); do
  if curl -sf -o /dev/null -X PUT --user "$JUDGE_ACCESS_KEY:$JUDGE_SECRET_KEY" --aws-sigv4 aws:amz:us-east-1:s3 http://127.0.0.1:9000/ready; then
    curl -sf -X DELETE --user "$JUDGE_ACCESS_KEY:$JUDGE_SECRET_KEY" --aws-sigv4 aws:amz:us-east-1:s3 http://127.0.0.1:9000/ready
    exit
  fi
  sleep 0.5
done
echo "$name did not start" >&2
tail -20 server.log >&2
exit 1
