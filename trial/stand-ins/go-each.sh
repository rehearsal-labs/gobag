# Runs each test of one Go package on its own, so one that hangs or crashes does not hide the rest.
# Appends lines of: suite, side, result, seconds, test.
# Usage: go-each.sh <suite> <side> <package folder> <limit in seconds> <pattern>
suite=$1 side=$2 folder=$3 limit=$4 pattern=$5
binary=$(mktemp -d)/tests
cd "$folder" && go test -c -o "$binary" . || exit 1
one() {
  log="$OUT/$suite-$side/$1.log"
  started=$(date +%s)
  timeout "$((limit + 10))" "$binary" -test.run "^$1\$" -test.timeout "${limit}s" -test.v > "$log" 2>&1
  status=$?
  result=failed
  if grep -q 'panic: test timed out' "$log" || [ $status = 124 ]; then result=hung
  elif [ $status = 0 ]; then result=passed; if grep -q "^--- SKIP: $1 " "$log"; then result=skipped; fi; fi
  echo "$suite $side $result $(($(date +%s) - started)) $1" >> "$OUT/stand-ins.txt"
}
export -f one
export suite side limit binary OUT
mkdir -p "$OUT/$suite-$side"
"$binary" -test.list "$pattern" | grep '^Test' | xargs -P 4 -I{} bash -c 'one {}'
