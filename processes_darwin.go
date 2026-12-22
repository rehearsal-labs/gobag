package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// stateEnded is the state of a process that is over and waits for its parent to collect it.
const stateEnded = 5

// processes lists this user's processes, without those that are over.
func processes() []process {
	table, _ := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Geteuid())
	var found []process
	for _, entry := range table {
		if entry.Proc.P_stat != stateEnded {
			found = append(found, describe(&entry))
		}
	}
	return found
}

func describe(entry *unix.KinfoProc) process {
	started := entry.Proc.P_starttime
	return process{
		identity: identity{pid: int(entry.Proc.P_pid), started: started.Sec*1e6 + int64(started.Usec)},
		parent:   int(entry.Eproc.Ppid), group: int(entry.Eproc.Pgid), name: unix.ByteSliceToString(entry.Proc.P_comm[:]),
	}
}

func processOf(pid int) process {
	entry, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return process{}
	}
	return describe(entry)
}

// arguments returns a process's command line. The system hands out the number of arguments, the
// program's path padded with zeros, the arguments and then the environment.
func arguments(pid int) []string {
	content, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(content) < 4 {
		return nil
	}
	count := int(binary.LittleEndian.Uint32(content))
	_, rest, _ := bytes.Cut(content[4:], []byte{0})
	parts := strings.Split(string(bytes.TrimLeft(rest, "\x00")), "\x00")
	return parts[:min(count, len(parts))]
}

// A separate process group keeps a Ctrl-C in the terminal away from a server, so it stays up
// while the command handles the Ctrl-C.
func serverAttributes(syscall.Signal) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
