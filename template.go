package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// Gobag sets up Postgres once and keeps the result as a template, which later runs copy. Each
// template lies in a folder of the cache, beside a checksum of everything in it.
const (
	templatePrefix = "postgres-"
	templateData   = "data"
	checksumName   = "checksum"
	// People switch between versions of Gobag, so the last few templates stay.
	keptTemplates = 4
	setUpLimit    = 2 * time.Minute
	lockLimit     = time.Minute
)

// ICU sorts the same on macOS and Linux. Its "shifted" variant skips punctuation when it
// compares, as the en_US.utf8 of the Docker image does, so queue2 sorts before queue_aaa.
var initdbOptions = []string{"-U", "postgres", "-A", "trust", "-E", "UTF8", "--locale=C", "--locale-provider=icu",
	"--icu-locale=und-u-ka-shifted", "--no-sync", "--no-instructions"}

var (
	errMissing = errors.New("there is no template")
	errDamaged = errors.New("the template is damaged")
)

// templateName names a template after everything that decides its content: Gobag's version, the
// options and the build of Postgres, and the time zone, which initdb writes into the settings.
func templateName(bundle string) string {
	hash := sha256.New()
	link, _ := os.Readlink("/etc/localtime")
	zone, _ := os.ReadFile("/etc/localtime")
	fmt.Fprintf(hash, "%s %q %q %q %q", version, initdbOptions, os.Getenv("TZ"), link, zone)
	for _, name := range []string{"postgres", "initdb"} {
		// The linker stores an id of the whole build near the start of the program, so there is no
		// need to read all of it.
		if program, err := os.Open(filepath.Join(bundle, "postgres", "bin", name)); err == nil {
			size, _ := program.Seek(0, io.SeekEnd)
			fmt.Fprintf(hash, " %d ", size)
			io.Copy(hash, io.NewSectionReader(program, 0, 64<<10))
			program.Close()
		}
	}
	return fmt.Sprintf("%s%x", templatePrefix, hash.Sum(nil)[:8])
}

// createData makes the run's Postgres data folder: a copy of the template, or the result of
// initdb when there is no whole template. That result is then kept as the template. Without a
// usable cache folder each start runs initdb, which is slow but works.
func createData(bundle, temporary, data string) error {
	name, damaged, keepIn, keepError := templateName(bundle), false, "", error(nil)
	// The first round needs no lock and no right to write. In the second, another Gobag may have
	// made the template while this one waited for the lock.
	for _, locked := range []bool{false, true} {
		for _, cache := range cacheFolders(temporary) {
			if keepIn != "" || !locked && !isTrusted(cache, temporary) {
				continue
			}
			if locked {
				var lock *os.File
				if lock, keepError = lockCache(cache, temporary); keepError != nil {
					continue
				}
				defer lock.Close()
				keepIn = cache
			}
			err := copyTemplate(filepath.Join(cache, name), data)
			if err != errMissing && err != errDamaged {
				return err
			}
			damaged = damaged || err == errDamaged
		}
	}
	if damaged {
		fmt.Fprintln(os.Stderr, "Gobag found its Postgres template damaged and is setting up Postgres again.")
	} else {
		fmt.Fprintln(os.Stderr, "Gobag is setting up Postgres. This happens once for each Gobag version and time zone.")
	}
	// initdb works in the run's folder, so a killed Gobag leaves nothing half done in the cache.
	deadline, cancel := context.WithTimeout(context.Background(), setUpLimit)
	defer cancel()
	initdb := exec.CommandContext(deadline, filepath.Join(bundle, "postgres", "bin", "initdb"), append([]string{"-D", data}, initdbOptions...)...)
	initdb.WaitDelay = 5 * time.Second
	if output, err := initdb.CombinedOutput(); err != nil {
		return fmt.Errorf("Postgres could not set up its data in %s: %v\n%s\nCheck the free space there, then run Gobag again.", data, err, output)
	}
	if keepIn != "" {
		keepError = keepTemplate(data, keepIn, name)
	}
	if keepError != nil {
		fmt.Fprintf(os.Stderr, "Gobag could not keep its Postgres template: %v\nEach start sets up Postgres again until that folder can be written and has free space.\n", keepError)
	}
	return nil
}

// cacheFolders lists where templates may be, best first. The one in the temporary folder is for
// users without a home folder, or with one that cannot be written.
func cacheFolders(temporary string) []string {
	folders := []string{filepath.Join(temporary, "gobag-cache-"+strconv.Itoa(os.Geteuid()))}
	if cache, err := os.UserCacheDir(); err == nil {
		folders = append([]string{filepath.Join(cache, "gobag")}, folders...)
	}
	return folders
}

// isTrusted refuses a cache that another user put into the shared temporary folder, because a
// template can hold settings that make Postgres run programs.
func isTrusted(cache, temporary string) bool {
	return filepath.Dir(cache) != temporary || isOwnFolder(cache)
}

func lockCache(cache, temporary string) (*os.File, error) {
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return nil, err
	}
	if !isTrusted(cache, temporary) {
		return nil, fmt.Errorf("%s is not a private folder of this user", cache)
	}
	return lockFile(filepath.Join(cache, lockName), lockLimit)
}

// copyTemplate copies a template into the run's folder and checks all of it on the way, so a run
// never starts from a template that lost files or whose files changed.
func copyTemplate(template, data string) error {
	before, err := os.Stat(template)
	if err != nil {
		return errMissing
	}
	recorded, _ := os.ReadFile(filepath.Join(template, checksumName))
	source := filepath.Join(template, templateData)
	checksum, err := cloneOrCopy(source, data)
	// A template that is still in its place was not being deleted by another Gobag meanwhile.
	after, gone := os.Stat(template)
	if err == nil && checksum == string(recorded) && gone == nil && os.SameFile(before, after) {
		// The time tells which templates are in use. A cache that cannot be written still works.
		os.Chtimes(template, time.Now(), time.Now())
		return nil
	}
	os.RemoveAll(data)
	if gone != nil {
		return errMissing
	}
	// When the template itself still reads well, the copy failed for another reason, such as a full disk.
	if checksum, readError := copyFolder(source, ""); err != nil && readError == nil && checksum == string(recorded) {
		return fmt.Errorf("Gobag could not copy its Postgres template to %s: %v\nCheck the free space there, then run Gobag again.", data, err)
	}
	return errDamaged
}

// keepTemplate saves a fresh data folder as the template and deletes the templates used longest
// ago. The caller holds the lock of the cache. A template takes its place in one step.
func keepTemplate(data, cache, name string) error {
	partial, template := filepath.Join(cache, "partial"), filepath.Join(cache, name)
	defer os.RemoveAll(partial)
	os.RemoveAll(partial)
	if err := os.Mkdir(partial, 0o700); err != nil {
		return err
	}
	checksum, err := cloneOrCopy(data, filepath.Join(partial, templateData))
	if err == nil {
		err = os.WriteFile(filepath.Join(partial, checksumName), []byte(checksum), 0o600)
	}
	if err == nil {
		discard(cache, template)
		err = os.Rename(partial, template)
	}
	templates, used := entries(cache, templatePrefix), map[string]int64{}
	for _, one := range templates {
		if info, err := os.Stat(one); err == nil {
			used[one] = info.ModTime().UnixNano()
		}
	}
	slices.SortFunc(templates, func(one, other string) int { return cmp.Compare(used[other], used[one]) })
	for _, old := range templates[min(keptTemplates, len(templates)):] {
		discard(cache, old)
	}
	return err
}

// discard takes a template out of its place in one step before it deletes it, so no other Gobag
// takes a half deleted one for whole.
func discard(cache, template string) {
	old := filepath.Join(cache, "old")
	os.RemoveAll(old)
	os.Rename(template, old)
	os.RemoveAll(old)
}

// cloneOrCopy copies a folder and returns the checksum of its source. On macOS the folder is
// cloned while the checksum is read, which takes no disk space. A clone keeps the permissions of
// its source, so a template in a read-only cache is copied, as where cloning does not work.
func cloneOrCopy(source, target string) (string, error) {
	if runtime.GOOS != "darwin" || unix.Access(source, unix.W_OK) != nil {
		return copyFolder(source, target)
	}
	cloned := make(chan error, 1)
	go func() { cloned <- cloneFolder(source, target) }()
	checksum, err := copyFolder(source, "")
	if <-cloned != nil {
		os.RemoveAll(target)
		return copyFolder(source, target)
	}
	return checksum, err
}

// copyFolder copies a folder with several workers at once and returns the checksum of what it
// read. Without a target it only reads, and checks the permissions too, for the sake of a clone. The template is about a thousand files, and one worker
// alone spends most of the start opening and closing them. Folders are private to the user, as
// Postgres demands of its data folder.
func copyFolder(source, target string) (string, error) {
	paths := make(chan string, 64)
	failures := make(chan error, 1)
	// Each path adds a number made of its name and content, so the order does not matter, and a
	// file or folder that is missing, new or changed changes the sum.
	var sum atomic.Uint64
	var workers sync.WaitGroup
	for range min(runtime.NumCPU(), 8) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			block := make([]byte, len(emptyBlock))
			for path := range paths {
				checksum, err := copyFile(source, target, path, block)
				sum.Add(uint64(checksum))
				if err != nil {
					select {
					case failures <- err:
					default:
					}
				}
			}
		}()
	}
	// A folder is visited before the files in it, so each file's folder exists when a worker gets the file.
	err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(source, path)
		if !entry.IsDir() {
			paths <- relative
			return nil
		}
		sum.Add(uint64(crc32.Checksum([]byte(relative+"/"), checksumTable)))
		if target == "" {
			info, err := entry.Info()
			if err == nil && info.Mode().Perm() != 0o700 {
				err = fs.ErrPermission
			}
			return err
		}
		return os.Mkdir(filepath.Join(target, relative), 0o700)
	})
	close(paths)
	workers.Wait()
	select {
	case failure := <-failures:
		return "", failure
	default:
		return strconv.FormatUint(sum.Load(), 16), err
	}
}

// copyFile copies one file and returns the checksum of its path and content. It leaves the empty
// parts of a file unwritten. Postgres fills its 16 MB log file with zeros ahead of use, and about
// half of that file is still empty. The copy reads the same as the source, and it takes less time
// and less memory or disk.
func copyFile(source, target, path string, block []byte) (uint32, error) {
	checksum := crc32.Checksum([]byte(path), checksumTable)
	from, err := os.Open(filepath.Join(source, path))
	if err != nil {
		return 0, err
	}
	defer from.Close()
	var to *os.File
	if target == "" {
		if info, err := from.Stat(); err != nil || info.Mode().Perm() != 0o600 {
			return 0, errors.Join(err, fs.ErrPermission)
		}
	} else {
		if to, err = os.OpenFile(filepath.Join(target, path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err != nil {
			return 0, err
		}
		defer to.Close()
	}
	size := int64(0)
	for {
		count, err := io.ReadFull(from, block)
		checksum = crc32.Update(checksum, checksumTable, block[:count])
		if to != nil && count > 0 && !isEmpty(block[:count]) {
			if _, err := to.WriteAt(block[:count], size); err != nil {
				return 0, err
			}
		}
		size += int64(count)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	if to == nil {
		return checksum, nil
	}
	if err := to.Truncate(size); err != nil {
		return 0, err
	}
	return checksum, to.Close()
}

// Processors compute this kind of checksum themselves, at several gigabytes a second.
var checksumTable = crc32.MakeTable(crc32.Castagnoli)

// A block stays small, because one of 256 KB for each worker makes Go collect garbage just as the
// copy starts, and that holds up all workers.
var emptyBlock = make([]byte, 64<<10)

func isEmpty(block []byte) bool {
	return bytes.Equal(block, emptyBlock[:len(block)])
}
