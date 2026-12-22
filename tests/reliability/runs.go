package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	runLimit  = time.Minute      // a short run, with the first set-up of Postgres in it
	stopLimit = 15 * time.Second // Gobag's own end after a stop signal, and the command's after a hard kill
	leftLimit = 5 * time.Second  // servers and run folder, counted from Gobag's end
)

// place is one attempt's own part of the disk. Every process of the attempt names a folder in it.
type place struct {
	folder    string // ends in a slash, so that place 1 is not found in the name of place 12
	temporary string
	home      string // empty leaves HOME unset
	gobag     string
	family    map[string]bool // processes seen as children of this place's processes
}

func (h *harness) place(name string) *place {
	folder := filepath.Join(h.folder, fmt.Sprintf("%s-%d", name, h.places.Add(1))) + "/"
	os.MkdirAll(folder+"tmp", 0o700)
	return &place{folder: folder, temporary: folder + "tmp", home: h.home, gobag: h.gobag, family: map[string]bool{}}
}

type running struct {
	place          *place
	command        *exec.Cmd
	output, errors string
	began, ended   time.Time
	over           chan struct{}
	hung           bool
}

func (h *harness) run(p *place, command ...string) *running {
	return h.launch(p, append([]string{"run", "--"}, command...)...)
}

// launch starts Gobag in a session of its own, without a terminal, so that a signal reaches that
// one process only. It gets a small environment, because the evidence is made public.
func (h *harness) launch(p *place, arguments ...string) *running {
	name := p.folder + strconv.FormatInt(h.places.Add(1), 10)
	r := &running{place: p, command: exec.Command(p.gobag, arguments...), over: make(chan struct{}), output: name + ".out", errors: name + ".err"}
	r.command.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + p.temporary}
	if p.home != "" {
		os.MkdirAll(p.home, 0o700)
		r.command.Env = append(r.command.Env, "HOME="+p.home)
	}
	r.command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	output, _ := os.Create(r.output)
	errors, _ := os.Create(r.errors)
	defer output.Close()
	defer errors.Close()
	r.command.Stdout, r.command.Stderr = output, errors
	r.began = time.Now()
	if err := r.command.Start(); err != nil {
		panic("the harness could not start Gobag: " + err.Error())
	}
	go func() { r.command.Wait(); r.ended = time.Now(); close(r.over) }()
	return r
}

func (r *running) endsWithin(limit time.Duration) bool {
	select {
	case <-r.over:
	case <-time.After(limit):
	}
	// When both are true at once, the first select picks one of them by chance.
	select {
	case <-r.over:
		return true
	default:
		return false
	}
}

// ready waits for the word of a waiting command, or for the last address that up prints.
func (r *running) ready() bool {
	for deadline := time.Now().Add(2 * runLimit); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		over := r.endsWithin(0)
		if text := read(r.output); strings.Contains(text, "ready\n") || strings.Contains(text, "KAFKA_BROKERS=") {
			return true
		}
		if over {
			return false
		}
	}
	return false
}

func read(path string) string {
	content, _ := os.ReadFile(path)
	return string(content)
}

func tail(text string, count int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return strings.Join(lines[max(0, len(lines)-count):], "\n")
}

// describe is the evidence of a failure: Gobag's words, the servers' logs and the processes.
func (r *running) describe() string {
	if r == nil {
		return ""
	}
	state := "still running"
	if r.endsWithin(0) {
		state = r.command.ProcessState.String() + " after " + r.ended.Sub(r.began).String()
	}
	text := fmt.Sprintf("\n$ %s\n%s\n\nstderr:\n%s\n\nstdout:\n%s\n", strings.Join(r.command.Args, " "), state, tail(read(r.errors), 40), tail(read(r.output), 20))
	logs, _ := filepath.Glob(r.place.temporary + "/gobag-*/*.log")
	for _, log := range logs {
		text += "\n" + log + ":\n" + tail(read(log), 30) + "\n"
	}
	text += "\nfolders: " + strings.Join(r.place.runFolders(), " ") + "\nprocesses:\n"
	for _, one := range r.place.look() {
		text += fmt.Sprintf("%d (parent %d) %s\n", one.pid, one.parent, one.command)
	}
	return text
}

type process struct {
	pid, parent int
	command     string
}

func (p process) program() string {
	return strings.TrimSuffix(filepath.Base(strings.SplitN(p.command, " ", 2)[0]), ":")
}

// isGobags tells the servers, and helpers that Gobag may start from its own program, from the
// processes of the command.
func (p process) isGobags() bool {
	return slices.Contains([]string{"postgres", "initdb", "valkey-server", "gobag"}, p.program())
}

// processes lists all processes except ended ones that wait to be collected.
func processes() []process {
	var lines []string
	if runtime.GOOS == "linux" {
		// Small Linux images have no ps.
		stats, _ := filepath.Glob("/proc/[0-9]*/stat")
		for _, path := range stats {
			// The name in brackets may hold spaces, so the state and the parent are read from behind it.
			stat, command := read(path), strings.ReplaceAll(read(filepath.Dir(path)+"/cmdline"), "\x00", " ")
			if fields := strings.Fields(stat[strings.LastIndex(stat, ")")+1:]); len(fields) > 1 {
				lines = append(lines, strings.Join([]string{filepath.Base(filepath.Dir(path)), fields[1], fields[0], command}, " "))
			}
		}
	} else {
		output, err := exec.Command("ps", "-axww", "-o", "pid=,ppid=,stat=,command=").Output()
		if err != nil {
			// An empty list would read as "nothing is left".
			panic("ps failed, so leftovers cannot be counted: " + err.Error())
		}
		lines = strings.Split(string(output), "\n")
	}
	var found []process
	for _, line := range lines {
		if fields := strings.Fields(line); len(fields) > 3 && fields[2][0] != 'Z' {
			pid, _ := strconv.Atoi(fields[0])
			parent, _ := strconv.Atoi(fields[1])
			found = append(found, process{pid, parent, strings.Join(fields[3:], " ")})
		}
	}
	return found
}

// look returns the living processes of this place. Postgres renames its own children to
// "postgres: ..." without a folder, so a child of a known process is remembered as known.
func (p *place) look() []process {
	all, found, known := processes(), []process(nil), map[int]bool{}
	for grew := true; grew; {
		grew = false
		for _, one := range all {
			key := fmt.Sprint(one.pid, one.command)
			named := strings.Contains(one.command, p.folder) || strings.Contains(one.command, p.temporary)
			if !known[one.pid] && one.pid != os.Getpid() && (named || known[one.parent] || p.family[key]) {
				known[one.pid], p.family[key], grew = true, true, true
				found = append(found, one)
			}
		}
	}
	return found
}

func (p *place) runFolders() []string {
	runs, _ := filepath.Glob(p.temporary + "/gobag-run-*")
	unnamed, _ := filepath.Glob(p.temporary + "/gobag-new-*")
	return append(runs, unnamed...)
}

// left waits until the servers and run folders, or the processes of the command, are gone. It
// names what is still there when the time since Gobag's end is over.
func (r *running) left(limit time.Duration, services bool) string {
	for {
		late, names := time.Since(r.ended) > limit, []string{}
		for _, one := range r.place.look() {
			if one.isGobags() == services {
				names = append(names, one.program())
			}
		}
		if services {
			for _, folder := range r.place.runFolders() {
				names = append(names, filepath.Base(folder)[:len("gobag-run")]+" folder")
			}
		}
		if len(names) == 0 {
			return ""
		}
		if late {
			slices.Sort(names)
			return fmt.Sprintf("%.0f s after Gobag's end still there: %s", limit.Seconds(), strings.Join(slices.Compact(names), ", "))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// sweep stops what a failed attempt left, so that it cannot disturb the next one: the command
// alone, or everything. It touches only processes of this place.
func (p *place) sweep(everything bool) {
	for wait, stopped := 0, false; wait < 100 && !stopped; wait++ {
		stopped = true
		for _, one := range p.look() {
			if one.isGobags() && !everything {
				continue
			}
			stopped = false
			// Postgres gives back its shared memory on SIGQUIT and not on SIGKILL, and macOS has 32 pieces in all.
			signal := syscall.SIGKILL
			if one.program() == "postgres" && wait < 50 {
				signal = syscall.SIGQUIT
			}
			syscall.Kill(one.pid, signal)
		}
		if !stopped {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if everything {
		exec.Command("chmod", "-R", "u+w", p.folder).Run()
		os.RemoveAll(p.folder)
	}
}

// usage counts what must not grow over many runs.
func (h *harness) usage() map[string]int {
	now := map[string]int{"child processes": 0}
	size, _ := exec.Command("du", "-sk", h.home).Output()
	now["KB in the cache folder"], _ = strconv.Atoi(strings.Fields(string(size) + " 0")[0])
	files, _ := os.ReadDir("/dev/fd")
	now["open files"] = len(files)
	for _, one := range processes() {
		if one.parent == os.Getpid() && one.program() != "ps" {
			now["child processes"]++
		}
	}
	segments, posix := []byte(read("/proc/sysvipc/shm")), []string(nil)
	if runtime.GOOS == "linux" {
		posix, _ = filepath.Glob("/dev/shm/PostgreSQL.*")
	} else {
		segments, _ = exec.Command("ipcs", "-m").Output()
	}
	now["shared memory segments"] = strings.Count(string(segments), "\n") + len(posix)
	return now
}

func (h *harness) watchUsage(scenario string, run func()) {
	before := h.usage()
	run()
	for name, after := range h.usage() {
		problem := ""
		if after > before[name] {
			problem = fmt.Sprintf("%s grew from %d to %d", name, before[name], after)
			// Which pieces are left, and who made them, is what points to the kill that left them.
			listing, _ := exec.Command("sh", "-c", "cat /proc/sysvipc/shm 2>/dev/null || ipcs -m -a; ls -l /dev/shm 2>/dev/null; ps -eo pid,ppid,etime,args | grep -E 'postgres|valkey|gobag' | grep -v grep").CombinedOutput()
			os.WriteFile(filepath.Join(h.evidence, "usage-"+strings.ReplaceAll(scenario+" "+name, " ", "-")+".txt"), listing, 0o644)
		}
		h.record(scenario+": "+name, "C8", problem, nil)
	}
}

// strays finds processes of any attempt, and on a machine of its own any server, at the very end.
func (h *harness) strays() string {
	for _, one := range processes() {
		if one.pid != os.Getpid() && (strings.Contains(one.command, h.folder) || onGitHub && one.isGobags()) {
			return "left running: " + one.command
		}
	}
	return ""
}

var onGitHub = os.Getenv("GITHUB_ACTIONS") == "true"
