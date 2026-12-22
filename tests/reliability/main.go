// Reliability tests for a built Gobag. They run the program as a user does, kill it, damage its
// files and count what stays behind. clients.go is a link to the clients of gobag demo.
//
//	go build -o build/reliability ./tests/reliability
//	build/reliability -gobag build/darwin-arm64/gobag -soak 60 -kills 24 -at-once 8 -rounds 2 -ramp 1,2,4,8 -hold 10s
package main

import (
	"cmp"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type harness struct {
	gobag, self, folder, home, small, evidence string
	stopAt                                     time.Time
	places                                     atomic.Int64

	// Measured on plain runs at the beginning.
	whole              string
	setup, start, stop time.Duration

	reporting    sync.Mutex
	tallies      []tally
	kinds, notes []string
}

func main() {
	if len(os.Args) > 3 && os.Args[1] == "helper" {
		os.Exit(helper(os.Args[2], os.Args[3], os.Args[4:]))
	}
	h := &harness{}
	flag.StringVar(&h.gobag, "gobag", "", "the built gobag, inside its bundle folder")
	flag.StringVar(&h.evidence, "evidence", "build/evidence", "the folder for the summary and the evidence of failures")
	flag.StringVar(&h.small, "small-folder", "", "an empty file system of about 64 MB, for the full disk")
	scenarios := flag.String("scenarios", "codes,kills,at-once,ramp,faults,soak", "the scenarios to run; kills has the hold beside it")
	soak := flag.Int("soak", 60, "start and stop cycles in a row")
	kills := flag.Int("kills", 24, "kills in all, spread evenly over four signals and three phases")
	codes := flag.Int("codes", 1, "rounds over all exit codes")
	atOnce := flag.Int("at-once", 8, "Gobags started at the same moment")
	rounds := flag.Int("rounds", 2, "rounds of Gobags started at the same moment")
	ramp := flag.String("ramp", "1,2,4,8", "how many Gobags to hold at once, step by step")
	hold := flag.Duration("hold", 10*time.Second, "how long one command uses all four services")
	limit := flag.Duration("limit", 24*time.Hour, "start no further attempts after this time")
	flag.Parse()

	h.gobag, _ = filepath.Abs(h.gobag)
	h.self, _ = os.Executable()
	h.stopAt = time.Now().Add(*limit)
	os.MkdirAll(h.evidence, 0o755)
	// Gobag starts its servers with real paths, and they are recognised by these.
	folder, _ := os.MkdirTemp("", "reliability-")
	h.folder, _ = filepath.EvalSymlinks(folder)
	h.home = h.folder + "/home"
	finish := func() (failures int) {
		(&place{folder: h.folder + "/", temporary: h.folder, family: map[string]bool{}}).sweep(true)
		return h.write()
	}
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, syscall.SIGINT, syscall.SIGTERM)
	go func() { <-interrupted; finish(); os.Exit(130) }()

	h.calibrate()
	run := func(name string, scenario func()) {
		if slices.Contains(strings.Split(*scenarios, ","), name) {
			began := time.Now()
			scenario()
			h.note("The scenario %s took %s.", name, time.Since(began).Round(time.Second))
		}
	}
	run("codes", func() { h.codes(*codes) })
	run("kills", func() {
		// The hold runs beside the kills, so it also shows that no kill disturbs another Gobag.
		h.watchUsage("kills and hold", func() {
			var holding sync.WaitGroup
			holding.Go(func() { h.hold(*hold) })
			h.kills(*kills)
			holding.Wait()
		})
	})
	run("at-once", func() { h.watchUsage("many at once", func() { h.atOnce(*atOnce, *rounds) }) })
	run("ramp", func() { h.ramp(*ramp) })
	// The faults come after the ramp, because a Postgres killed by SIGKILL uses up one of the 32
	// shared memory segments of a Mac.
	run("faults", h.faults)
	run("soak", func() { h.watchUsage("soak", func() { h.soak(*soak) }) })
	h.record("after everything", "C8", h.strays(), nil)
	if finish() > 0 {
		os.Exit(1)
	}
}

// each runs independent attempts, four at the same time, until the count or the time is reached.
func (h *harness) each(count int, attempt func(index int)) {
	var next atomic.Int64
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			for index := int(next.Add(1)) - 1; index < count && time.Now().Before(h.stopAt); index = int(next.Add(1)) - 1 {
				attempt(index)
			}
		})
	}
	workers.Wait()
}

// tally counts the attempts of one scenario under one contract.
type tally struct {
	scenario, contract, first string
	attempts, failures        int
}

// measured is the contract of attempts that only measure. They do not fail the test.
const measured = "-"

var changing = regexp.MustCompile(`/\S+|[0-9]+`)

// record counts one attempt, with an empty problem for a pass. It keeps the evidence of the first
// failure of each kind. Failures that differ only in a path or a number are of one kind.
func (h *harness) record(scenario, contract, problem string, r *running) {
	h.reporting.Lock()
	defer h.reporting.Unlock()
	index := slices.IndexFunc(h.tallies, func(one tally) bool { return one.scenario == scenario && one.contract == contract })
	if index < 0 {
		index = len(h.tallies)
		h.tallies = append(h.tallies, tally{scenario: scenario, contract: contract})
	}
	one := &h.tallies[index]
	one.attempts++
	if problem == "" {
		return
	}
	one.failures++
	kind := scenario + contract + changing.ReplaceAllString(problem, "#")
	if slices.Contains(h.kinds, kind) {
		return
	}
	h.kinds = append(h.kinds, kind)
	name := fmt.Sprintf("%02d-%s.txt", len(h.kinds), regexp.MustCompile(`\W+`).ReplaceAllString(contract+" "+scenario, "-"))
	line := fmt.Sprintf("%s, %s: %s (%s)\n", scenario, contract, problem, name)
	fmt.Print(line)
	os.WriteFile(filepath.Join(h.evidence, name), []byte(line+r.describe()), 0o644)
	one.first = cmp.Or(one.first, problem+" ("+name+")")
}

func (h *harness) note(format string, values ...any) {
	h.reporting.Lock()
	defer h.reporting.Unlock()
	h.notes = append(h.notes, fmt.Sprintf(format, values...))
	fmt.Println(h.notes[len(h.notes)-1])
}

// write prints and saves the summary, and returns the number of failures.
func (h *harness) write() (failures int) {
	h.reporting.Lock()
	defer h.reporting.Unlock()
	row := "| %s | %s | %d | %d | %s |\n"
	text := fmt.Sprintf("## Gobag on %s-%s\n\n| Scenario | Contract | Attempts | Failures | First failure |\n| --- | --- | ---: | ---: | --- |\n", runtime.GOOS, runtime.GOARCH)
	slices.SortStableFunc(h.tallies, func(one, other tally) int { return cmp.Compare(one.scenario, other.scenario) })
	for _, one := range h.tallies {
		text += fmt.Sprintf(row, strings.ReplaceAll(one.scenario, "|", "\\|"), one.contract, one.attempts, one.failures, strings.ReplaceAll(one.first, "\n", " "))
	}
	for _, contract := range []string{"C1", "C2", "C3", "C4", "C5", "C6", "C7", "C8"} {
		total := tally{}
		for _, one := range h.tallies {
			if one.contract == contract {
				total.attempts, total.failures = total.attempts+one.attempts, total.failures+one.failures
			}
		}
		text += fmt.Sprintf(row, "**In all**", contract, total.attempts, total.failures, "")
		failures += total.failures
	}
	text += "\n- " + strings.Join(h.notes, "\n- ") + "\n"
	fmt.Print("\n", text)
	os.WriteFile(filepath.Join(h.evidence, "summary.md"), []byte(text), 0o644)
	return failures
}
