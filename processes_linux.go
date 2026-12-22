package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// processes lists the processes, without those that are over and wait for their parent to collect them.
func processes() []process {
	var found []process
	folders, _ := os.ReadDir("/proc")
	for _, folder := range folders {
		if pid, err := strconv.Atoi(folder.Name()); err == nil {
			if one, state := describe(pid); one.pid > 0 && state != "Z" && state != "X" {
				found = append(found, one)
			}
		}
	}
	return found
}

func describe(pid int) (process, string) {
	content, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	// The name stands in brackets and may hold brackets and spaces itself, so the fields are
	// counted from behind its last bracket.
	stat := string(content)
	opening, closing := strings.Index(stat, "("), strings.LastIndex(stat, ")")
	if opening < 0 || closing < opening {
		return process{}, ""
	}
	fields := strings.Fields(stat[closing+1:])
	if len(fields) < 20 {
		return process{}, ""
	}
	parent, _ := strconv.Atoi(fields[1])
	group, _ := strconv.Atoi(fields[2])
	started, _ := strconv.ParseInt(fields[19], 10, 64)
	return process{identity: identity{pid: pid, started: started}, parent: parent, group: group, name: stat[opening+1 : closing]}, fields[0]
}

func processOf(pid int) process {
	one, _ := describe(pid)
	return one
}

func arguments(pid int) []string {
	content, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	return strings.Split(strings.TrimSuffix(string(content), "\x00"), "\x00")
}

// A separate process group keeps a Ctrl-C in the terminal away from a server, so it stays up
// while the command handles the Ctrl-C. Linux also stops the server itself when Gobag is gone,
// which still works when Gobag and its watcher are killed together. Linux ties this to the
// thread that started the server, and Go ends a thread only if a goroutine is locked to it.
func serverAttributes(quit syscall.Signal) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: quit}
}
