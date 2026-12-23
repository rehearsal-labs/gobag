# Puts the pinned AWS CLI for Linux x64 into bin/.
set -e
curl -fsSL --retry 5 --retry-all-errors -o aws.zip https://awscli.amazonaws.com/awscli-exe-linux-x86_64-2.44.7.zip
echo '814ff4b326b77832924082ce5b23a562795d56972db977a6fe0a64ff683c7129  aws.zip' | sha256sum --check --quiet
unzip -q aws.zip
./aws/install --install-dir "$PWD/cli" --bin-dir "$PWD/bin"
rm -r aws aws.zip
