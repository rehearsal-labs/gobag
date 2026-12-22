package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const anyCode = -1

// first is a command that reads the whole database with its first query, then writes and reads.
func (h *harness) first(p *place) []string {
	return []string{h.self, "helper", "first", p.folder, h.whole}
}

// passes checks that a run ends in time with this exit code. A run that ends with another code
// than 0 must say why, with the word given. A run that hangs is killed, with all it started.
func (h *harness) passes(scenario, contract string, r *running, limit time.Duration, code int, word string) bool {
	if !r.endsWithin(limit) {
		problem := fmt.Sprintf("Gobag did not end within %.0f s", limit.Seconds())
		h.record(scenario, "C6", problem, r)
		if contract != "C6" {
			h.record(scenario, contract, problem, r)
		}
		r.command.Process.Kill()
		<-r.over
		r.hung = true
		r.place.sweep(false)
		return false
	}
	if contract != "C6" {
		h.record(scenario, "C6", "", nil)
	}
	got, said, problem := r.command.ProcessState.ExitCode(), read(r.errors), ""
	if code != anyCode && got != code {
		problem = fmt.Sprintf("exit code %d, want %d: %s", got, code, tail(said, 1))
	} else if got != 0 && !strings.Contains(said, word) || strings.Contains(said, "goroutine ") {
		problem = fmt.Sprintf("exit code %d, but stderr does not say %q: %s", got, word, tail(said, 1))
	}
	h.record(scenario, contract, problem, r)
	return problem == ""
}

// clean checks that a run left no server and no folder. After a hang the kill was the harness's own.
func (h *harness) clean(scenario string, r *running) bool {
	if r.hung {
		return false
	}
	problem := r.left(leftLimit, true)
	h.record(scenario, "C1", problem, r)
	return problem == ""
}

func random(limit time.Duration) time.Duration { return rand.N(max(limit, time.Millisecond)) }

func (h *harness) calibrate() {
	p := h.place("calibrate")
	defer p.sweep(true)
	finish := func(r *running) *running {
		if !r.endsWithin(2*runLimit) || !r.command.ProcessState.Success() {
			fmt.Println("A plain run of Gobag fails, so nothing can be tested.", r.describe())
			p.sweep(true)
			os.Exit(2)
		}
		return r
	}
	r := finish(h.run(p, "true"))
	h.setup = r.ended.Sub(r.began)
	// A second after the start the database is whole in any case. What it holds then is the measure.
	r = finish(h.run(p, "sh", "-c", `sleep 1; exec "$0" helper first "$1" ""`, h.self, p.folder))
	h.whole = tail(read(r.output), 1)
	for range 5 {
		r = h.run(p, "echo", "ready")
		r.ready()
		printed := time.Now()
		finish(r)
		h.start, h.stop = h.start+printed.Sub(r.began)/5, h.stop+r.ended.Sub(printed)/5
	}
	h.note("Plain runs: %d ms for the first run, then %d ms to start and %d ms to stop. A whole database has %s.",
		h.setup.Milliseconds(), h.start.Milliseconds(), h.stop.Milliseconds(), h.whole)
}

func (h *harness) soak(count int) {
	p := h.place("soak")
	defer p.sweep(true)
	var starts, cycles []time.Duration
	for done := 0; done < count && time.Now().Before(h.stopAt); done++ {
		var r *running
		switch done % 3 {
		case 0:
			r = h.launch(p, "demo")
			h.passes("soak: demo", "C7", r, runLimit, 0, "")
		case 1:
			r = h.run(p, "true")
			h.passes("soak: run -- true", "C7", r, runLimit, 0, "")
		case 2:
			r = h.run(p, h.first(p)...)
			h.passes("soak: run, first query", "C4", r, runLimit, 0, "")
			if began, err := strconv.ParseInt(strings.SplitN(read(r.output), "\n", 2)[0], 10, 64); err == nil {
				starts = append(starts, time.Unix(0, began).Sub(r.began))
			}
		}
		h.clean("soak", r)
		cycles = append(cycles, r.ended.Sub(r.began))
		os.Remove(r.output)
		os.Remove(r.errors)
	}
	for name, times := range map[string][]time.Duration{"Start, from the launch of Gobag to the command's first instruction": starts, "Whole cycle": cycles} {
		if slices.Sort(times); len(times) > 0 {
			h.note("%s: median %d ms, 99th percentile %d ms, worst %d ms, %d runs.", name, times[len(times)/2].Milliseconds(),
				times[(len(times)*99+99)/100-1].Milliseconds(), times[len(times)-1].Milliseconds(), len(times))
		}
	}
}

func (h *harness) kills(count int) {
	signals := []syscall.Signal{syscall.SIGKILL, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP}
	names := []string{"SIGKILL", "SIGTERM", "SIGINT", "SIGHUP"}
	h.each(count, func(index int) {
		phase := []string{"start", "command", "stop"}[index/4%3]
		h.kill("kills: "+names[index%4]+" during ", signals[index%4], phase)
	})
}

func (h *harness) kill(scenario string, signal syscall.Signal, phase string) {
	p := h.place("kill")
	defer p.sweep(true)
	var r *running
	// A Gobag that has ended before its kill is no attempt.
	for landed := false; !landed; landed = r.command.Process.Signal(signal) == nil {
		// The shell stays the parent of the waiting program, as in sh -c 'migrate && test'.
		command, moment := []string{"sh", "-c", `"$0" helper wait "$1" && true`, h.self, p.folder}, h.start
		if phase == "stop" {
			command, moment = []string{"echo", "ready"}, h.stop
		}
		r = h.run(p, command...)
		if phase != "start" && !r.ready() {
			h.record(scenario+phase, "C6", "the command did not start", r)
			r.command.Process.Kill()
			return
		}
		time.Sleep(random(moment))
	}
	// A start can be quicker than usual, and then the kill met the running command.
	time.Sleep(200 * time.Millisecond)
	if phase == "start" && strings.Contains(read(r.output), "ready") {
		phase = "command"
	}
	scenario += phase
	ended := h.passes(scenario, "C6", r, stopLimit, anyCode, "")
	clean := h.clean(scenario, r)
	if phase == "command" && signal == syscall.SIGKILL {
		h.record(scenario+", the command", "C1", r.left(stopLimit, false), r)
	} else if phase == "command" {
		// After a hang the harness has stopped the command itself, and what it received still counts.
		problem := r.left(leftLimit, false)
		if !strings.Contains(read(r.output), "received "+signal.String()) {
			problem = "the signal did not reach the command's grandchild. " + problem
		}
		h.record(scenario, "C2", problem, r)
	}
	if !ended {
		return
	}
	p.sweep(false)
	next := h.run(p, h.first(p)...)
	if h.passes("kills: the next run", "C4", next, runLimit, 0, "") && clean {
		h.clean("kills: the next run", next)
	}
}

func (h *harness) atOnce(count, rounds int) {
	home := h.folder + "/home-at-once"
	for round := 0; round < rounds && time.Now().Before(h.stopAt); round++ {
		scenario, contract := fmt.Sprintf("%d at once", count), "C4"
		if round == 0 {
			scenario, contract = scenario+", empty cache", "C3"
		}
		h.together(scenario, contract, home, count, false)
	}
}

// ramp holds more and more Gobags at once, until some of them fail. That is a measurement: the
// system's limits decide it. Leaving something behind or hanging is still a failure.
func (h *harness) ramp(steps string) {
	for _, step := range strings.Split(steps, ",") {
		count, _ := strconv.Atoi(step)
		waiting, firstError := h.together("ramp: "+step+" held at once", measured, h.home, count, true)
		h.note("Ramp: %d of %d ran together. %s", waiting, count, firstError)
		if firstError != "" {
			return
		}
	}
}

// together starts a number of Gobags at the same moment in one temporary folder. Held ones wait
// for each other, so that all their servers run at the same time.
func (h *harness) together(scenario, contract, home string, count int, held bool) (waiting int, firstError string) {
	p := h.place("together")
	defer p.sweep(true)
	p.home = home
	command := h.first(p)
	if held {
		command[2] = "together"
	}
	var runs []*running
	for range count {
		runs = append(runs, h.run(p, command...))
	}
	for _, r := range runs {
		if held && r.ready() {
			waiting++
		}
	}
	os.WriteFile(p.folder+"go", []byte("go"), 0o600)
	last := runs[0]
	for _, r := range runs {
		if !h.passes(scenario, contract, r, 2*runLimit, 0, "") && firstError == "" {
			firstError = "The first error: " + tail(read(r.errors), 20)
		}
		if r.ended.After(last.ended) {
			last = r
		}
	}
	h.clean(scenario, last)
	return waiting, firstError
}

func (h *harness) hold(length time.Duration) {
	p := h.place("hold")
	defer p.sweep(true)
	r := h.run(p, h.self, "helper", "hold", p.folder, length.String())
	h.passes("hold", "C6", r, length+runLimit, 0, "")
	h.clean("hold", r)
	h.note("Hold for %s: %s", length, tail(read(r.output), 1))
}

func (h *harness) codes(rounds int) {
	notAllowed := h.folder + "/not-allowed"
	os.WriteFile(notAllowed, []byte("#!/bin/sh\n"), 0o600)
	commands := map[int][]string{126: {notAllowed}, 127: {"no-such-command"}}
	for _, code := range []int{0, 1, 2, 3, 255} {
		commands[code] = []string{"sh", "-c", "exit " + strconv.Itoa(code)}
	}
	for _, signal := range []int{1, 2, 9, 13, 15} {
		commands[128+signal] = []string{"sh", "-c", fmt.Sprintf("kill -%d $$", signal)}
	}
	for range rounds {
		for code, command := range commands {
			p := h.place("code")
			r := h.run(p, command...)
			h.passes("exit codes", "C7", r, runLimit, code, "")
			h.clean("exit codes", r)
			p.sweep(true)
		}
	}
}
