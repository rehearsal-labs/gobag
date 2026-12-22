# Counts the results in $OUT/stand-ins.txt and lists what failed on Gobag but passed on the real service.
{
  echo '| suite | side | passed | failed | hung | skipped |'
  echo '| --- | --- | --- | --- | --- | --- |'
  awk '{ side[$1 " | " $2]; n[$1 " | " $2, $3]++ }
    END { for (s in side) printf "| %s | %d | %d | %d | %d |\n", s, n[s, "passed"], n[s, "failed"], n[s, "hung"], n[s, "skipped"] }' "$OUT/stand-ins.txt" | sort
  echo
  echo 'Failed or hung on Gobag, passed on the real service:'
  awk '{ test = $5; for (i = 6; i <= NF; i++) test = test " " $i }
    $2 == "gobag" && ($3 == "failed" || $3 == "hung") { bad[$1 ": " test] = $3 }
    $2 != "gobag" && $3 == "passed" { good[$1 ": " test] }
    END { for (t in bad) if (t in good) print "- " t " (" bad[t] ")" }' "$OUT/stand-ins.txt" | sort
} | tee -a "$GITHUB_STEP_SUMMARY"
