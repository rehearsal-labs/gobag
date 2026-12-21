package main

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// cloneFolder makes an APFS clone of everything in a folder, without the one skipped, with one
// call for each entry. The clone shares the source's disk space until a file changes. It fails
// on other file systems and across two disks.
func cloneFolder(source, target, skipped string) error {
	entries, err := os.ReadDir(source)
	if err == nil {
		err = os.Mkdir(target, 0o700)
	}
	for _, entry := range entries {
		if path := filepath.Join(source, entry.Name()); err == nil && path != skipped {
			err = unix.Clonefile(path, filepath.Join(target, entry.Name()), unix.CLONE_NOFOLLOW)
		}
	}
	return err
}
