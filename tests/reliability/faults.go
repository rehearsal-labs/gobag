package main

import (
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// fault is one thing that goes wrong. Without arguments the run reads the whole database.
// taken keeps the listeners on the usual ports. One that nothing refers to is closed when Go
// collects memory, and the port would be free again.
var taken []net.Listener

type fault struct {
	name, contract string
	prepare        func(p *place)
	arguments      []string
	during         func(p *place, r *running) (problem string) // once the command or up is ready
	limit          time.Duration
	code           int
	word           string // stderr must hold it when the exit code is not 0
}

func (h *harness) fault(f fault) {
	p := h.place("fault")
	defer p.sweep(true)
	if f.prepare != nil {
		f.prepare(p)
	}
	if f.arguments == nil {
		f.arguments = append([]string{"run", "--"}, h.first(p)...)
	}
	for index := range f.arguments {
		f.arguments[index] = strings.ReplaceAll(f.arguments[index], "FOLDER", p.folder)
	}
	r := h.launch(p, f.arguments...)
	if f.during != nil {
		problem := "Gobag did not start"
		if r.ready() {
			problem = f.during(p, r)
		}
		if problem != "" {
			h.record(f.name, f.contract, problem, r)
		}
	}
	h.passes(f.name, f.contract, r, max(f.limit, stopLimit), f.code, f.word)
	h.clean(f.name, r)
}

func (h *harness) faults() {
	newHome := func(p *place) { p.home = p.folder + "home" }
	oldHome := func(p *place) {
		newHome(p)
		exec.Command("cp", "-Rp", h.home, p.home).Run()
	}
	faults := []fault{
		{name: "HOME unset", contract: "C3", prepare: func(p *place) { p.home = "" }},
		{name: "cache read-only and empty", contract: "C3", prepare: func(p *place) { newHome(p); os.Mkdir(p.home, 0o500) }},
		{name: "cache read-only with a template", contract: "C3", prepare: func(p *place) {
			oldHome(p)
			exec.Command("chmod", "-R", "a-w", p.home).Run()
		}},
		{name: "the command ignores SIGTERM", contract: "C6", arguments: []string{"run", "--", h.self, "helper", "stubborn", "FOLDER"},
			during: func(p *place, r *running) string { r.command.Process.Signal(syscall.SIGTERM); return "" }, limit: 30 * time.Second, code: anyCode},
		{name: "the test set a Valkey password", contract: "C6", arguments: []string{"run", "--", h.self, "helper", "password", "FOLDER"}},
		{name: "gobag demo | head -1", contract: "C6", prepare: func(p *place) { p.gobag = "/bin/sh" }, arguments: []string{"-c", `"$0" demo | head -1`, h.gobag}},
	}
	for name, damage := range map[string]func(template string){
		"pg_control deleted":    func(template string) { os.Remove(template + "/global/pg_control") },
		"pg_control emptied":    func(template string) { os.Truncate(template+"/global/pg_control", 0) },
		"one table deleted":     func(template string) { os.Remove(template + "/base/5/1259") },
		"one table cut short":   func(template string) { os.Truncate(template+"/base/5/1255", 64<<10) },
		"all databases deleted": func(template string) { os.RemoveAll(template + "/base") },
		"only an empty folder":  func(template string) { os.RemoveAll(template); os.Mkdir(template, 0o700) },
	} {
		faults = append(faults, fault{name: "template: " + name, contract: "C3", prepare: func(p *place) { oldHome(p); damage(templateFolder(p.home)) }})
	}
	for range 5 {
		name := "template: killed while it is made"
		faults = append(faults, fault{name: name, contract: "C3", prepare: func(p *place) {
			newHome(p)
			r := h.run(p, "true")
			time.Sleep(random(h.setup))
			r.command.Process.Kill()
			<-r.over
			h.clean(name, r)
		}})
	}
	for file, server := range map[string]string{"valkey-server": "Valkey", "postgres/bin/postgres": "Postgres", "postgres/bin/initdb": "Postgres"} {
		faults = append(faults, fault{name: file + " is missing", contract: "C6", arguments: []string{"demo"}, code: 1, word: server,
			prepare: func(p *place) { newHome(p); p.gobag = h.bundleWithout(p, file) }})
	}
	for program, server := range map[string]string{"valkey-server": "Valkey", "postgres": "Postgres"} {
		kill := func(p *place, r *running) string { return killServer(p, program) }
		faults = append(faults,
			fault{name: "run: " + server + " dies", contract: "C5", during: kill, code: 7, word: server, arguments: []string{"run", "--", "sh", "-c", "echo ready; sleep 3; exit 7"}},
			fault{name: "up: " + server + " dies", contract: "C5", during: kill, code: 1, word: server, arguments: []string{"up"}})
	}
	if onGitHub {
		// Nothing else listens on the usual ports there.
		faults = append(faults, fault{name: "up: usual ports taken", contract: "C6", arguments: []string{"up"},
			prepare: func(p *place) {
				for _, address := range []string{"127.0.0.1:5432", "127.0.0.1:9092"} {
					if listener, err := net.Listen("tcp", address); err == nil {
						taken = append(taken, listener)
					}
				}
			},
			during: func(p *place, r *running) (problem string) {
				if text := read(r.output); strings.Contains(text, ":5432/") || strings.Contains(text, ":9092\n") {
					problem = "up printed a port that was taken"
				}
				r.command.Process.Signal(syscall.SIGINT)
				return problem
			}})
	}
	h.each(len(faults), func(index int) { h.fault(faults[index]) })
	if h.small == "" {
		return
	}
	// With less and less space left, the disk is full at another step each time.
	for _, free := range []int{40, 34, 32, 31, 30, 29, 28, 24, 16, 8, 0} {
		h.fault(fault{name: "full disk, " + strconv.Itoa(free) + " MB free", contract: "C6", arguments: []string{"demo"}, code: anyCode, word: "space", prepare: func(p *place) {
			p.temporary = h.small + "/tmp"
			os.RemoveAll(p.temporary)
			os.Remove(h.small + "/filler")
			os.Mkdir(p.temporary, 0o700)
			var disk syscall.Statfs_t
			syscall.Statfs(h.small, &disk)
			os.WriteFile(h.small+"/filler", make([]byte, int64(disk.Bavail)*int64(disk.Bsize)-int64(free)<<20), 0o600)
		}})
	}
}

// templateFolder finds the Postgres data folder in the cache, wherever Gobag keeps it.
func templateFolder(home string) (found string) {
	filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if strings.HasSuffix(path, "/global/pg_control") {
			found = filepath.Dir(filepath.Dir(path))
		}
		return nil
	})
	if found == "" {
		panic("the harness found no template to damage")
	}
	return found
}

// bundleWithout makes a bundle of links that lacks one file. Gobag looks for its servers beside
// its real file, so gobag itself is a copy.
func (h *harness) bundleWithout(p *place, missing string) string {
	from, to := filepath.Dir(h.gobag)+"/", p.folder+"bundle/"
	os.MkdirAll(to+"postgres/bin", 0o755)
	for _, file := range []string{"valkey-server", "postgres/lib", "postgres/share", "postgres/bin/postgres", "postgres/bin/initdb"} {
		if file != missing {
			os.Symlink(from+file, to+file)
		}
	}
	exec.Command("cp", h.gobag, to+"gobag").Run()
	return to + "gobag"
}

func killServer(p *place, program string) string {
	signal := syscall.SIGKILL
	if runtime.GOOS == "darwin" && !onGitHub && program == "postgres" {
		// SIGKILL would use up one of the 32 shared memory segments of a person's Mac until it restarts.
		signal = syscall.SIGQUIT
	}
	for _, one := range p.look() {
		if one.program() == program && strings.Contains(one.command, p.folder) {
			syscall.Kill(one.pid, signal)
			return ""
		}
	}
	return "the harness found no server to kill"
}
