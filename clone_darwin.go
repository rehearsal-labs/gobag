package main

import "golang.org/x/sys/unix"

// cloneFolder makes an APFS clone of a folder and everything in it with one call. The clone
// shares the source's disk space until a file changes. It fails on other file systems and
// across two disks.
func cloneFolder(source, target string) error {
	return unix.Clonefile(source, target, unix.CLONE_NOFOLLOW)
}
