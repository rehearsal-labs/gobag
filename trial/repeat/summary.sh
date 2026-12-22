# Counts the attempts of each side in $OUT/results.txt.
awk '{ n[$1]++; if ($3 != 0) failed[$1]++; if ($4 != 0) seen[$1]++ }
  END { print "| side | attempts | failed | printed the error |\n| --- | --- | --- | --- |"
        for (side in n) printf "| %s | %d | %d | %d |\n", side, n[side], failed[side], seen[side] | "sort" }' \
  "$OUT/results.txt" | tee -a "$GITHUB_STEP_SUMMARY"
