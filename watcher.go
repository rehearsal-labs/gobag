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
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Gobag starts itself again in two roles that a person never types. The watcher outlives Gobag
// and cleans up when Gobag was killed. The starter tells the watcher which process the command
// is, then turns into the command. Both hold an end of one pipe as file 3. Nothing but Gobag and
// the starter can write to it, so the pipe ends when Gobag is gone, however it went.
const (
	internalArgument = "internal"
	watcherRole      = "watch"
	starterRole      = "command"
	finished         = "finished"
	commandGrace     = 10 * time.Second
	serverGrace      = 5 * time.Second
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
	if lock, err := lockFile(filepath.Join(folder, lockName), serverGrace); err == nil {
		defer lock.Close()
	}
	clean(folder)
	// A server that was just being started at the kill had no command line to find it by yet.
	time.Sleep(time.Second)
	clean(folder)
	<-stopped
}

// becomeCommand tells the watcher which process this is, then replaces it with the command. Had
// Gobag told the watcher after the start instead, a kill in between would leave a command running
// that the watcher does not know.
func becomeCommand(command []string) int {
	self, pipe := processOf(os.Getpid()), os.NewFile(3, "pipe")
	fmt.Fprintln(pipe, self.pid, self.started, self.group)
	pipe.Close()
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
func clean(folder string) {
	end(func() []process { return serversOf(folder) }, func(one process) syscall.Signal { return quitSignals[one.name] }, serverGrace)
	releaseSharedMemory(folder)
	os.RemoveAll(folder)
	os.RemoveAll(unnamed(folder))
}

// serversOf finds a run's servers by their command lines, which name a folder inside the run's
// folder. No process id has to be on record for that, and none can belong to another program.
func serversOf(folder string) []process {
	var found []process
	for _, one := range processes() {
		if _, isServer := quitSignals[one.name]; !isServer {
			continue
		}
		for _, argument := range arguments(one.pid) {
			if strings.HasPrefix(argument, folder+string(filepath.Separator)) {
				found = append(found, one)
				break
			}
		}
	}
	return found
}
