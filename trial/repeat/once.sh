# Runs one test file once and appends one line to $OUT/results.txt: side, attempt, exit code and the
# number of times the error under study was printed. Keeps the full output of failed attempts only.
# Usage: once.sh <side> <attempt> <pattern> <folder> <command>...
side=$1 attempt=$2 pattern=$3 folder=$4
shift 4
log=$(mktemp)
status=0
(cd "$folder" && "$@") > "$log" 2>&1 || status=$?
echo "$side $attempt $status $(grep -c "$pattern" "$log")" >> "$OUT/results.txt"
if [ "$status" != 0 ]; then mkdir -p "$OUT/failed" && cp "$log" "$OUT/failed/$side-$attempt.log"; fi
rm -f "$log"
