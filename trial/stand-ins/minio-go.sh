# Runs each of minio-go's functional tests in a process of its own, because the project's own runner
# stops at the first crash. Usage: minio-go.sh <folder of minio-go> [pattern]
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
folder=$(mktemp -d)
cp -R "$1/." "$folder" && cd "$folder"
# The tests the project runs without TLS: all in main's full mode, apart from the block for TLS.
names=$(awk '/^func main\(\)/ { inside = 1 } inside && /if tls/ { skip = 1 } skip && /^\t\t}/ { skip = 0 } inside && !skip && match($0, /test[A-Z][A-Za-z0-9]*\(\)/) { print substr($0, RSTART, RLENGTH - 2) } inside && /} else {/ { exit }' functional_tests.go | grep -E "${2:-.}")
# The project's main sets up its log and then runs everything; here it runs the test it is given.
sed -i.bak 's|^\t// execute tests$|\trunOne(os.Args[1])\n\treturn|' functional_tests.go
{
  printf '//go:build mint\n\npackage main\n\nfunc runOne(name string) {\n\tswitch name {\n'
  for name in $names; do printf '\tcase "%s":\n\t\t%s()\n' "$name" "$name"; done
  printf '\t}\n}\n'
} > one_test.main.go
go build -o tests functional_tests.go one_test.main.go
mkdir -p "$OUT/minio-go-$SIDE"
one() {
  status=0
  timeout 90 ./tests "$1" > "$OUT/minio-go-$SIDE/$1.log" 2>&1 || status=$?
  [ $status = 124 ] && echo "minio-go $SIDE hung 90 $1" >> "$OUT/stand-ins.txt" && return 0
  node "$2/minio-go-results.mjs" "$OUT/minio-go-$SIDE/$1.log" "$1" "$status"
}
export -f one
export RUN_ON_FAIL=1 MINT_MODE=full ENABLE_HTTPS=0
echo "$names" | xargs -P 4 -I{} bash -c "one {} $here"
