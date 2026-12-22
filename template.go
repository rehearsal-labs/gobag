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
	"strings"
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

// ICU's "shifted" variant skips punctuation when it compares, here with symbols, as the en_US.utf8
// of the Docker image does, so queue2 sorts before queue_aaa. The macOS and Linux builds have
// different versions of ICU, which sort some Chinese, Japanese and Korean text differently.
var initdbOptions = []string{"-U", "postgres", "-A", "trust", "-E", "UTF8", "--locale=C", "--locale-provider=icu",
	"--icu-locale=und-u-ka-shifted-kv-symbol", "--no-sync", "--no-instructions", "--no-clean"}

// Each connection is a new process of Postgres. To read the language tag above, ICU loads a table
// that takes each of them up to 12 ms. This is the same order in ICU's own spelling, which needs no
// table. initdb and CREATE DATABASE write a tag whatever they are given, so it is set in the catalog.
// The second line leaves initdb's 8 MB of log behind, which each run would copy for nothing.
const finishTemplate = "UPDATE pg_database SET datlocale = '@colAlternate=shifted;kv=symbol'\n" +
	"SELECT pg_switch_wal()\n"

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
	fmt.Fprintf(hash, "%s %q %q %q %q %q", version, initdbOptions, finishTemplate, os.Getenv("TZ"), link, zone)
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
// usable cache folder each start runs initdb, which is slow but works. On macOS the copy is there
// before the template is checked, so the caller asks check what is wrong with it. With recheck set,
// createData returns only a copy that is proven whole.
func createData(bundle, temporary, data string, recheck bool) (check func() error, err error) {
	name, damaged, keepIn, keepError := templateName(bundle), false, "", error(nil)
	// The first round needs no lock and no right to write. In the second, another Gobag may have
	// made the template while this one waited for the lock.
	for _, locked := range []bool{false, true} {
		for _, cache := range cacheFolders(temporary) {
			if keepIn != "" || !locked && (recheck || !isTrusted(cache, temporary)) {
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
			check, err := copyTemplate(filepath.Join(cache, name), data)
			if err == nil && locked {
				err = check()
			}
			if err != errMissing && err != errDamaged {
				return check, err
			}
			os.RemoveAll(data)
			damaged = damaged || err == errDamaged
		}
	}
	if damaged {
		fmt.Fprintln(os.Stderr, "Gobag found its Postgres template damaged and is setting up Postgres again.")
	} else {
		fmt.Fprintln(os.Stderr, "Gobag is setting up Postgres. This happens once for each Gobag version and time zone.")
	}
	// initdb works in the run's folder, so a killed Gobag leaves nothing half done in the cache. When
	// it fails, its files stay for reclaimMemory.
	deadline, cancel := context.WithTimeout(context.Background(), setUpLimit)
	defer cancel()
	initdb := exec.CommandContext(deadline, filepath.Join(bundle, "postgres", "bin", "initdb"), append([]string{"-D", data}, initdbOptions...)...)
	finish := exec.CommandContext(deadline, postgresProgram(bundle), "--single", "-D", data,
		"-c", "fsync=off", "-c", "wal_recycle=off", "-c", "exit_on_error=on", "postgres")
	finish.Stdin = strings.NewReader(finishTemplate)
	for _, step := range []*exec.Cmd{initdb, finish} {
		step.WaitDelay = 5 * time.Second
		if output, err := step.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("Postgres could not set up its data in %s: %v\n%s\nCheck the free space there, then run Gobag again.", data, err, output)
		}
	}
	if keepIn != "" {
		keepError = keepTemplate(data, keepIn, name)
	}
	if keepError != nil {
		fmt.Fprintf(os.Stderr, "Gobag could not keep its Postgres template: %v\nEach start sets up Postgres again until that folder can be written and has free space.\n", keepError)
	}
	return func() error { return nil }, nil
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
// never starts from a template that lost files or whose files changed. For a clone, which is there
// at once, the caller has to call check. A copy is checked already.
func copyTemplate(template, data string) (check func() error, err error) {
	before, err := os.Stat(template)
	if err != nil {
		return nil, errMissing
	}
	recorded, _ := os.ReadFile(filepath.Join(template, checksumName))
	source := filepath.Join(template, templateData)
	read, cloned := cloneOrCopy(source, data)
	check = sync.OnceValue(func() error {
		checksum, err := read()
		// A template that is still in its place was not being deleted by another Gobag meanwhile.
		after, gone := os.Stat(template)
		if err == nil && checksum == string(recorded) && gone == nil && os.SameFile(before, after) {
			// The time tells which templates are in use. A cache that cannot be written still works.
			os.Chtimes(template, time.Now(), time.Now())
			return nil
		}
		if gone != nil {
			return errMissing
		}
		// When the template itself still reads well, the copy failed for another reason, such as a full disk.
		if checksum, readError := copyFolder(source, ""); err != nil && readError == nil && checksum == string(recorded) {
			return fmt.Errorf("Gobag could not copy its Postgres template to %s: %v\nCheck the free space there, then run Gobag again.", data, err)
		}
		return errDamaged
	})
	if cloned {
		return check, nil
	}
	return check, check()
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
	read, _ := cloneOrCopy(data, filepath.Join(partial, templateData))
	checksum, err := read()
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

// cloneOrCopy copies a folder. read returns the checksum of its source. On macOS the folder is cloned,
// which takes no disk space. Its source is read afterwards, because the two slow each other down, and
// read waits for that. A clone keeps the permissions of its source, so a template in a read-only
// cache is copied, as where cloning does not work.
func cloneOrCopy(source, target string) (read func() (string, error), cloned bool) {
	if runtime.GOOS == "darwin" && unix.Access(source, unix.W_OK) == nil {
		if cloneFolder(source, target) == nil {
			read := sync.OnceValues(func() (string, error) { return copyFolder(source, "") })
			go read()
			return read, true
		}
		os.RemoveAll(target)
	}
	checksum, err := copyFolder(source, target)
	return func() (string, error) { return checksum, err }, false
}

// copyFolder copies a folder with several workers at once and returns the checksum of what it
// read. Without a target it only reads, and checks the permissions too, for the sake of a clone.
// The template is about a thousand files, and one worker alone spends most of the start opening and
// closing them. More than four slow each other down on macOS. Folders are private to the user, as
// Postgres demands of its data folder.
func copyFolder(source, target string) (string, error) {
	paths := make(chan string, 64)
	failures := make(chan error, 1)
	// Each path adds a number made of its name and content, so the order does not matter, and a
	// file or folder that is missing, new or changed changes the sum.
	var sum atomic.Uint64
	var workers sync.WaitGroup
	for range min(runtime.NumCPU(), 4) {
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
