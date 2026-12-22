package main

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Gobag starts itself again in two roles that a person never types. The watcher outlives Gobag
// and cleans up when Gobag was killed. The starter tells the watcher which process the command
// is, waits until the services answer, then turns into the command. Both hold an end of one pipe as
// file 3. Nothing but Gobag and the starter can write to it, so the pipe ends when Gobag is gone,
// however it went. The starter gets the command's settings through a pipe of its own as file 4.
const (
	internalArgument = "internal"
	watcherRole      = "watch"
	starterRole      = "command"
	finished         = "finished"
	released         = "begin"
	commandGrace     = 10 * time.Second
)

func internal(roleArguments []string) int {
	var status unix.Stat_t
	piped := unix.Fstat(3, &status) == nil && status.Mode&unix.S_IFMT == unix.S_IFIFO
	switch {
	case piped && len(roleArguments) == 3 && roleArguments[0] == watcherRole && strings.HasPrefix(filepath.Base(roleArguments[1]), runFolderPrefix):
		if grace, err := time.ParseDuration(roleArguments[2]); err == nil {
			watch(roleArguments[1], grace)
			return 0
		}
	case piped && len(roleArguments) > 1 && roleArguments[0] == starterRole:
		return becomeCommand(roleArguments[1:])
	}
	fmt.Fprintf(os.Stderr, "Gobag keeps the word %s for processes it starts itself.\nRun gobag --help to see what you can run.\n", internalArgument)
	return 2
}

// startWatcher starts the watcher of a run whose folder does not exist yet, so there is no
// moment in which a killed Gobag leaves something that nobody knows of.
func (s *services) startWatcher(executable string) error {
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	s.watcher, s.pipe = exec.Command(executable, internalArgument, watcherRole, s.folder, commandGrace.String()), writer
	s.watcher.Dir, s.watcher.ExtraFiles = "/", []*os.File{reader}
	// A session of its own keeps the terminal's signals away from the watcher.
	s.watcher.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return s.watcher.Start()
}

// watch waits until Gobag has finished, or is gone without having finished.
func watch(folder string, grace time.Duration) {
	// Whoever stops all of Gobag's processes with one signal should not stop the clean-up.
	signal.Ignore(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	command := &tree{}
	for lines := bufio.NewScanner(os.NewFile(3, "pipe")); lines.Scan(); {
		if lines.Text() == finished {
			return
		}
		var root process
		fmt.Sscan(lines.Text(), &root.pid, &root.started, &root.group)
		command = newTree(root)
	}

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		end(command.processes, func(process) syscall.Signal { return syscall.SIGTERM }, grace)
	}()
	// A Gobag that starts now would take the lock and clean this folder too, and start later for it.
	if lock, err := lockFile(filepath.Join(folder, lockName), stopLimit); err == nil {
		defer lock.Close()
	}
	// No copy of Gobag is left that could start a server: each held the pipe until it had become
	// that server. The last one may not show its command line yet, so the folder stays for a second look.
	endServers(folder, "")
	time.Sleep(time.Second)
	clean(filepath.Dir(os.Args[0]), folder)
	<-stopped
}

// startCommand starts the starter before the services, so that its own start costs no time after them.
func (s *services) startCommand(command []string) error {
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	child := exec.Command(s.watcher.Path, append([]string{internalArgument, starterRole}, command...)...)
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	child.ExtraFiles = []*os.File{s.pipe, reader}
	// With a process group of its own, the whole command can be signalled in one step. In a
	// terminal it stays in Gobag's group instead, because the terminal sends Ctrl-C and Ctrl-Z to
	// one group and lets only that group read.
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: foregroundGroup() == 0}
	if err := child.Start(); err != nil {
		writer.Close()
		return fmt.Errorf("Gobag could not start %s: %v\nRun Gobag again.", command[0], err)
	}
	s.command, s.settings, s.exited = child, writer, make(chan struct{})
	go func() { child.Wait(); close(s.exited) }()
	return nil
}

// release lets the command begin, with these settings added to its environment.
func (s *services) release(settings []string) {
	fmt.Fprintln(s.settings, strings.Join(append(settings, released), "\n"))
	s.settings.Close()
	s.settings = nil
}

// becomeCommand tells the watcher which process this is, waits for the settings, then replaces the
// process with the command. Had Gobag told the watcher after the start instead, a kill in between
// would leave a command running that the watcher does not know.
func becomeCommand(command []string) int {
	self, pipe := processOf(os.Getpid()), os.NewFile(3, "pipe")
	fmt.Fprintln(pipe, self.pid, self.started, self.group)
	pipe.Close()
	settings := os.NewFile(4, "settings")
	for lines := bufio.NewScanner(settings); ; {
		if !lines.Scan() {
			// Gobag ended before the services answered.
			return 1
		}
		if lines.Text() == released {
			break
		}
		name, value, _ := strings.Cut(lines.Text(), "=")
		os.Setenv(name, value)
	}
	settings.Close()
	path, err := exec.LookPath(command[0])
	if err == nil {
		err = &fs.PathError{Op: "exec", Path: path, Err: syscall.Exec(path, command, os.Environ())}
	}
	fmt.Fprintf(os.Stderr, "Gobag could not start %s: %v\nCheck the command's name and that it can run.\n", command[0], err)
	// The shell's own codes: 126 for a command that may not run, 127 for one that is not found.
	if errors.Is(err, fs.ErrPermission) {
		return 126
	}
	return 127
}

// identity tells a process from a later one with the same process id, which the system reuses.
type identity struct {
	pid     int
	started int64
}

type process struct {
	identity
	parent, group int
	name          string
}

// tree finds the processes of a command: the command, its descendants, and the members of its
// process group when it has one of its own. It remembers the processes it has seen, because one
// whose parent has ended is no longer linked to the command.
type tree struct {
	group int
	known map[identity]bool
}

func newTree(root process) *tree {
	found := &tree{known: map[identity]bool{root.identity: true}}
	if root.group == root.pid {
		found.group = root.group
	}
	return found
}

func (t *tree) processes() []process {
	table, belongs := processes(), map[int]bool{}
	var found []process
	for grew := true; grew; {
		grew = false
		for _, one := range table {
			if !belongs[one.pid] && (t.known[one.identity] || belongs[one.parent] || t.group > 0 && one.group == t.group) {
				belongs[one.pid], t.known[one.identity], grew = true, true, true
				found = append(found, one)
			}
		}
	}
	return found
}

// signal sends a signal to the whole tree. The system signals a process group in one step, so a
// process that is started at that moment gets it too. Outside the group each process is signalled
// alone. The tree is read first, because the signal may end a parent and hide its children.
func (t *tree) signal(received syscall.Signal) {
	members := t.processes()
	if t.group > 0 {
		syscall.Kill(-t.group, received)
	}
	for _, one := range members {
		if t.group == 0 || one.group != t.group {
			syscall.Kill(one.pid, received)
		}
	}
}

// end sends each process found its stop signal once, and SIGKILL when the grace is over. After
// SIGKILL only the system itself can hold a process, so end gives up five seconds later.
func end(find func() []process, stop func(process) syscall.Signal, grace time.Duration) {
	signalled := map[identity]bool{}
	for began := time.Now(); time.Since(began) < grace+5*time.Second; time.Sleep(20 * time.Millisecond) {
		left := find()
		if len(left) == 0 {
			return
		}
		for _, one := range left {
			if time.Since(began) >= grace {
				syscall.Kill(one.pid, syscall.SIGKILL)
			} else if !signalled[one.identity] {
				signalled[one.identity] = true
				syscall.Kill(one.pid, stop(one))
			}
		}
	}
}

// clean stops the servers of a run whose Gobag is gone and deletes its folder.
func clean(bundle, folder string) {
	endServers(folder, "")
	reclaimMemory(bundle, folder)
	os.RemoveAll(folder)
	os.RemoveAll(unnamed(folder))
}

// endServers stops the servers of a run, or only those with the program's name when it is given.
func endServers(folder, program string) {
	end(func() []process {
		return slices.DeleteFunc(serversOf(folder), func(one process) bool { return program != "" && one.name != program })
	}, func(one process) syscall.Signal { return quitSignals[one.name] }, stopLimit)
}

// serversOf finds a run's servers by their command lines, which name a folder inside the run's
// folder. No process id has to be on record for that, and none can belong to another program. The
// processes that Postgres starts are its own to stop. Once it is gone, they are found by the name
// of the run, which they carry in place of a command line.
func serversOf(folder string) []process {
	var servers, orphans []process
	for _, one := range processes() {
		if _, isServer := quitSignals[one.name]; !isServer {
			continue
		}
		line := arguments(one.pid)
		if slices.ContainsFunc(line, func(argument string) bool { return strings.HasPrefix(argument, folder+string(filepath.Separator)) }) {
			servers = append(servers, one)
		} else if len(line) > 0 && strings.HasPrefix(line[0], "postgres: "+filepath.Base(folder)+": ") {
			orphans = append(orphans, one)
		}
	}
	if slices.ContainsFunc(servers, func(one process) bool { return one.name == "postgres" }) {
		return servers
	}
	return append(servers, orphans...)
}
