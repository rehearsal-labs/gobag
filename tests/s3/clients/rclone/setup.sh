# Puts the pinned rclone for Linux x64 into bin/.
set -e
curl -fsSL --retry 5 --retry-all-errors -o rclone.zip https://downloads.rclone.org/v1.76.1/rclone-v1.76.1-linux-amd64.zip
echo '76e009a1d5d9325eeec3f9e0f6140c48f7b06a8cc66cec4d8ce8f1024ffa6c31  rclone.zip' | sha256sum --check --quiet
unzip -q -o -j rclone.zip '*/rclone' -d bin
rm rclone.zip
