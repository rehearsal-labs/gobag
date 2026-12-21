package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/twmb/franz-go/pkg/kfake"
)

// Each run keeps everything in one temporary folder. Its lock file is held for the whole run,
// so a later Gobag knows the run is over when it can take the lock. A folder gets its run name
// only once its lock is held, so no other Gobag ever sees a run folder without a held lock.
const (
	newFolderPattern = "gobag-new-*"
	runFolderPrefix  = "gobag-run-"
	lockName         = "lock"
	postgresData     = "postgres"
	valkeyData       = "valkey"
	issues           = "https://github.com/rehearsal-labs/gobag/issues"
)

type server struct {
	name      string
	program   string
	arguments func(port int) []string
	ready     func(s *server) bool
	quit      syscall.Signal
	command   *exec.Cmd
	exited    chan struct{}
	port      int
}

type services struct {
	folder    string
	lock      *os.File
	postgres  *server
	valkey    *server
	s3        *http.Server
	s3Port    int
	kafka     *kfake.Cluster
	kafkaPort int
}

// start starts the four services. With usual set, each takes its usual port when that port is free.
func start(usual bool) (*services, error) {
	if os.Geteuid() == 0 {
		return nil, errors.New("Gobag does not run as root, because Postgres refuses to. Run Gobag as a normal user.")
	}
	executable, err := os.Executable()
	if err == nil {
		executable, err = filepath.EvalSymlinks(executable)
	}
	if err != nil {
		return nil, fmt.Errorf("Gobag could not find its own files: %v\nInstall gobag again.", err)
	}
	bundle := filepath.Dir(executable)
	template, folder, lock, err := prepare(bundle)
	if err != nil {
		return nil, err
	}
	started := &services{folder: folder, lock: lock}
	ports := [4]int{}
	if usual {
		ports = [4]int{5432, 6379, 9000, 9092}
	}

	data := filepath.Join(folder, postgresData)
	// The data is thrown away, so Postgres may stop at once with SIGQUIT and skip its checkpoint.
	started.postgres = &server{name: "Postgres", program: filepath.Join(bundle, "postgres", "bin", "postgres"),
		quit: syscall.SIGQUIT, ready: func(*server) bool { return postgresReady(data) },
		arguments: func(port int) []string {
			return []string{"-D", data, "-p", strconv.Itoa(port),
				"-c", "listen_addresses=127.0.0.1", "-c", "unix_socket_directories=",
				"-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off"}
		}}
	postgresStarted := make(chan error, 1)
	go func() { postgresStarted <- started.startPostgres(template, data, ports[0]) }()

	// Both servers name a folder inside the run folder in their command line. That proves later
	// that a leftover process is this run's.
	valkeyFolder := filepath.Join(folder, valkeyData)
	started.valkey = &server{name: "Valkey", program: filepath.Join(bundle, "valkey-server"),
		quit: syscall.SIGTERM, ready: valkeyReady,
		arguments: func(port int) []string {
			return []string{"--port", strconv.Itoa(port), "--bind", "127.0.0.1", "--save", "", "--appendonly", "no",
				"--dir", valkeyFolder, "--set-proc-title", "no"}
		}}
	valkeyError := os.Mkdir(valkeyFolder, 0o700)
	if valkeyError == nil {
		valkeyError = started.valkey.launch(folder, ports[1])
	}

	s3Listener, s3Error := listen(ports[2])
	if s3Error == nil {
		started.s3Port = s3Listener.Addr().(*net.TCPAddr).Port
		// Buckets are created on first use, so tests need no setup step.
		faker := gofakes3.New(s3mem.New(), gofakes3.WithAutoBucket(true), gofakes3.WithLogger(gofakes3.DiscardLog()))
		started.s3 = &http.Server{Handler: faker.Server()}
		go started.s3.Serve(s3Listener)
	}

	kafkaListener, kafkaError := listen(ports[3])
	if kafkaError == nil {
		started.kafkaPort = kafkaListener.Addr().(*net.TCPAddr).Port
		// One partition per new topic, as in Kafka's own default, keeps messages in order.
		started.kafka, kafkaError = kfake.NewCluster(kfake.NumBrokers(1), kfake.AllowAutoTopicCreation(), kfake.DefaultNumPartitions(1),
			kfake.ListenFn(func(string, string) (net.Listener, error) { return kafkaListener, nil }))
	}

	if err := errors.Join(<-postgresStarted, valkeyError, portError("S3", s3Error), portError("Kafka", kafkaError)); err != nil {
		started.stop()
		return nil, err
	}
	return started, nil
}

func portError(name string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("Gobag could not open a port for %s: %v\nRun Gobag again.", name, err)
}

func (s *services) environment() []string {
	return []string{
		"DATABASE_URL=postgres://postgres@" + address(s.postgres.port) + "/postgres?sslmode=disable",
		"REDIS_URL=redis://" + address(s.valkey.port),
		"AWS_ENDPOINT_URL_S3=http://" + address(s.s3Port),
		"KAFKA_BROKERS=" + address(s.kafkaPort),
	}
}

// stop stops the four services and deletes the run folder. The error says the folder is still there.
func (s *services) stop() error {
	if s.s3 != nil {
		s.s3.Close()
	}
	if s.kafka != nil {
		s.kafka.Close()
	}
	s.postgres.stop()
	// Valkey looks for a stop signal only ten times a second, but obeys a command at once. The
	// signal still stops it when it refuses the command, as it does once a test sets a password.
	if valkeyReady(s.valkey) {
		valkey(s.valkey.port, "SHUTDOWN", "NOSAVE")
	}
	s.valkey.stop()
	err := os.RemoveAll(s.folder)
	s.lock.Close()
	return err
}

// prepare cleans up after runs that ended without stopping their services, creates the Postgres
// template on the first run of this version, and makes this run's folder.
func prepare(bundle string) (template, folder string, lock *os.File, err error) {
	cache, err := os.UserCacheDir()
	if err == nil {
		cache = filepath.Join(cache, "gobag")
		err = os.MkdirAll(filepath.Join(cache, version), 0o755)
	}
	if err != nil {
		return "", "", nil, fmt.Errorf("Gobag could not use its cache folder: %v\nCheck that the folder can be written, then run Gobag again.", err)
	}
	// The servers' command lines hold the real path, so leftovers are looked up by the real path too.
	temporary := os.TempDir()
	if realPath, err := filepath.EvalSymlinks(temporary); err == nil {
		temporary = realPath
	}
	removeLeftovers(temporary)

	template = filepath.Join(cache, version, postgresData)
	if err := createTemplate(bundle, cache, template); err != nil {
		return "", "", nil, err
	}

	folder, err = os.MkdirTemp(temporary, newFolderPattern)
	if err == nil {
		lock, err = lockFile(filepath.Join(folder, lockName), true)
	}
	if err == nil {
		runFolder := filepath.Join(temporary, runFolderPrefix+strings.TrimPrefix(filepath.Base(folder), strings.TrimSuffix(newFolderPattern, "*")))
		if err = os.Rename(folder, runFolder); err == nil {
			return template, runFolder, lock, nil
		}
		lock.Close()
	}
	os.RemoveAll(folder)
	return "", "", nil, fmt.Errorf("Gobag could not create its folder in %s: %v\nCheck that the folder can be written and has free space, then run Gobag again.", temporary, err)
}

// createTemplate runs initdb once for each Gobag version. A lock in the cache folder keeps two
// Gobags from creating the same template at the same time.
func createTemplate(bundle, cache, template string) error {
	if _, err := os.Stat(template); err == nil {
		return nil
	}
	lock, err := lockFile(filepath.Join(cache, lockName), true)
	if err != nil {
		return fmt.Errorf("Gobag could not lock its cache folder %s: %v\nCheck that the folder can be written, then run Gobag again.", cache, err)
	}
	defer lock.Close()
	if _, err := os.Stat(template); err == nil {
		return nil
	}
	fmt.Fprintln(os.Stderr, "Gobag is setting up Postgres. This happens once for each Gobag version.")
	partial := template + ".partial"
	os.RemoveAll(partial)
	// ICU sorts the same on macOS and Linux. Its "shifted" variant skips punctuation when it
	// compares, as the en_US.utf8 of the Docker image does, so queue2 sorts before queue_aaa.
	initdb := exec.Command(filepath.Join(bundle, "postgres", "bin", "initdb"), "-D", partial, "-U", "postgres",
		"-A", "trust", "-E", "UTF8", "--locale=C", "--locale-provider=icu", "--icu-locale=und-u-ka-shifted", "--no-sync", "--no-instructions")
	if output, err := initdb.CombinedOutput(); err != nil {
		return fmt.Errorf("Postgres could not create its template in %s: %v\n%s\nCheck that this folder can be written, then run Gobag again.", cache, err, output)
	}
	if err := os.Rename(partial, template); err != nil {
		return fmt.Errorf("Gobag could not save its Postgres template in %s: %v\nCheck that this folder can be written, then run Gobag again.", cache, err)
	}
	return nil
}

func lockFile(path string, wait bool) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(file.Fd()), how); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

// removeLeftovers stops the servers of runs whose Gobag was killed and deletes their folders.
func removeLeftovers(temporary string) {
	folders, _ := filepath.Glob(filepath.Join(temporary, runFolderPrefix+"*"))
	for _, folder := range folders {
		if !isOwnFolder(folder) {
			continue
		}
		// A folder with a run name always has a lock file. Without one, it is not Gobag's.
		if info, err := os.Lstat(filepath.Join(folder, lockName)); err != nil || !info.Mode().IsRegular() {
			continue
		}
		lock, err := lockFile(filepath.Join(folder, lockName), false)
		if err != nil {
			continue
		}
		stopLeftover(folder, readPid(pidPath(folder, "Postgres")), syscall.SIGQUIT)
		stopLeftover(folder, readPid(pidPath(folder, "Valkey")), syscall.SIGTERM)
		os.RemoveAll(folder)
		lock.Close()
	}
	// A Gobag killed before its folder got a run name leaves it behind with no server in it. A
	// starting Gobag renames its folder within a moment, so one that is a minute old is abandoned.
	unnamed, _ := filepath.Glob(filepath.Join(temporary, newFolderPattern))
	for _, folder := range unnamed {
		if info, err := os.Lstat(folder); err == nil && isOwnFolder(folder) && time.Since(info.ModTime()) > time.Minute {
			os.RemoveAll(folder)
		}
	}
}

// isOwnFolder reports whether a path is a folder as this user's Gobag makes it: a real folder,
// owned by this user and private to them. A file or another user's folder with a matching name
// is left alone.
func isOwnFolder(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return false
	}
	status, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(status.Uid) == os.Geteuid()
}

// stopLeftover stops a process only while its command line names a folder inside the run's folder,
// because the system reuses process ids and the recorded one may now belong to another program.
func stopLeftover(folder string, pid int, signal syscall.Signal) {
	inside := folder + string(filepath.Separator)
	for wait := 0; pid > 0 && wait < 1000 && strings.Contains(commandLine(pid), inside); wait++ {
		switch wait {
		case 0:
			syscall.Kill(pid, signal)
		case 500:
			syscall.Kill(pid, syscall.SIGKILL)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func commandLine(pid int) string {
	if runtime.GOOS == "linux" {
		arguments, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		return strings.ReplaceAll(string(arguments), "\x00", " ")
	}
	output, _ := exec.Command("ps", "-ww", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	return string(output)
}

// pidPath is where Gobag records a server's process id, for the clean-up after a hard kill.
func pidPath(folder, name string) string {
	return filepath.Join(folder, strings.ToLower(name)+".pid")
}

func readPid(path string) int {
	content, _ := os.ReadFile(path)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(content)))
	return pid
}

// startPostgres copies the template and starts Postgres on the copy. Nine files in ten belong to
// the databases, in the folder base, and Postgres needs those only once a client connects. So it
// starts as soon as the other files are there, and base is copied meanwhile. An empty base stands
// in until the copy is whole and takes its place in one step, so Postgres never sees half of it.
func (s *services) startPostgres(template, data string, usual int) error {
	source, base := filepath.Join(template, "base"), filepath.Join(data, "base")
	err := copyTemplate(template, data, source)
	if err == nil {
		err = os.Mkdir(base, 0o700)
	}
	if err != nil {
		return copyError(data, err)
	}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		whole := filepath.Join(s.folder, "base")
		if err = copyTemplate(source, whole, ""); err == nil {
			// os.Rename refuses to replace a folder, even an empty one.
			err = syscall.Rename(whole, base)
		}
	}()
	if usual > 0 {
		// A client may already be waiting at the usual port, so Postgres answers there only when
		// its databases are in place.
		<-copied
	}
	launched := s.postgres.launch(s.folder, usual)
	if <-copied; err != nil {
		return copyError(data, err)
	}
	return launched
}

func copyError(data string, err error) error {
	return fmt.Errorf("Gobag could not copy its Postgres template to %s: %v\nCheck the free space there, then run Gobag again.", data, err)
}

// copyTemplate copies a folder of the template, without the folder skipped in it.
func copyTemplate(source, target, skipped string) error {
	// On macOS the folder is cloned, which is near instant. Where it cannot be, the files are copied.
	if cloneFolder(source, target, skipped) == nil {
		return nil
	}
	os.RemoveAll(target)
	return copyFolder(source, target, skipped)
}

// copyFolder copies a folder with several workers at once. The template is about a thousand
// files, and one worker alone spends most of the start opening and closing them. Folders are
// private to the user, as Postgres demands of its data folder.
func copyFolder(source, target, skipped string) error {
	paths := make(chan string, 64)
	failures := make(chan error, 1)
	var workers sync.WaitGroup
	for range min(runtime.NumCPU(), 8) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			block := make([]byte, len(emptyBlock))
			for path := range paths {
				if err := copyFile(filepath.Join(source, path), filepath.Join(target, path), block); err != nil {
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
		if path == skipped {
			return filepath.SkipDir
		}
		relative, _ := filepath.Rel(source, path)
		if entry.IsDir() {
			return os.Mkdir(filepath.Join(target, relative), 0o700)
		}
		paths <- relative
		return nil
	})
	close(paths)
	workers.Wait()
	select {
	case failure := <-failures:
		return failure
	default:
		return err
	}
}

// copyFile leaves the empty parts of a file unwritten. Postgres fills its 16 MB log file with
// zeros ahead of use, and about half of that file is still empty. The copy reads the same as the
// source, and it takes less time and less memory or disk.
func copyFile(source, target string, block []byte) error {
	from, err := os.Open(source)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer to.Close()
	size := int64(0)
	for {
		count, err := io.ReadFull(from, block)
		if count > 0 && !isEmpty(block[:count]) {
			if _, err := to.WriteAt(block[:count], size); err != nil {
				return err
			}
		}
		size += int64(count)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if err := to.Truncate(size); err != nil {
		return err
	}
	return to.Close()
}

// A block stays small, because one of 256 KB for each worker makes Go collect garbage just as the
// copy starts, and that holds up all workers.
var emptyBlock = make([]byte, 64<<10)

func isEmpty(block []byte) bool {
	return bytes.Equal(block, emptyBlock[:len(block)])
}

// launch starts a server and waits until it answers. When the server exits first, another
// program probably took the port in the meantime, so it tries again on a new one.
func (s *server) launch(folder string, usual int) error {
	logPath := filepath.Join(folder, strings.ToLower(s.name)+".log")
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("Gobag could not write the log of %s: %v\nCheck the free space in %s, then run Gobag again.", s.name, err, folder)
	}
	defer log.Close()
	for range 3 {
		if s.port, err = freePort(usual); err != nil {
			return portError(s.name, err)
		}
		usual = 0
		s.command, s.exited = exec.Command(s.program, s.arguments(s.port)...), make(chan struct{})
		s.command.Stdout, s.command.Stderr = log, log
		// A separate process group keeps a Ctrl-C in the terminal away from the server, so it
		// stays up while the command handles the Ctrl-C.
		s.command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := s.command.Start(); err != nil {
			return fmt.Errorf("Gobag could not start %s: %v\nInstall gobag again.", s.name, err)
		}
		os.WriteFile(pidPath(folder, s.name), []byte(strconv.Itoa(s.command.Process.Pid)), 0o600)
		go func(command *exec.Cmd, exited chan struct{}) { command.Wait(); close(exited) }(s.command, s.exited)
		if s.answered() {
			return nil
		}
		s.stop()
	}
	content, _ := os.ReadFile(logPath)
	lines := strings.Split(strings.TrimSpace(string(content)), "\n")
	return fmt.Errorf("%s did not start. The end of its log:\n%s\nRun Gobag again. If %s fails the same way, report these lines at %s.",
		s.name, strings.Join(lines[max(0, len(lines)-15):], "\n"), s.name, issues)
}

// answered waits until the server answers. It reports false when the server exits or a minute passes.
func (s *server) answered() bool {
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		select {
		case <-s.exited:
			return false
		default:
			if s.ready(s) {
				return true
			}
		}
	}
	return false
}

func (s *server) stop() {
	// A program that could not be started has no process.
	if s == nil || s.command == nil || s.command.Process == nil {
		return
	}
	s.command.Process.Signal(s.quit)
	select {
	case <-s.exited:
	case <-time.After(10 * time.Second):
		s.command.Process.Kill()
		<-s.exited
	}
}

// postgresReady reads the status line that Postgres writes into postmaster.pid, as pg_ctl does.
func postgresReady(data string) bool {
	content, _ := os.ReadFile(filepath.Join(data, "postmaster.pid"))
	lines := strings.Split(string(content), "\n")
	return len(lines) > 7 && strings.TrimSpace(lines[7]) == "ready"
}

// valkeyReady accepts an answer only from the process this run started. Another program can take
// the port between Gobag finding it free and Valkey opening it, and would answer in Valkey's place.
func valkeyReady(s *server) bool {
	info, err := valkey(s.port, "INFO", "server")
	return err == nil && strings.Contains(info, "process_id:"+strconv.Itoa(s.command.Process.Pid)+"\r\n")
}

// listen opens the usual port when no program answers on it, and a free port otherwise. Answering
// is checked first because macOS lets two programs listen on one port at different addresses.
func listen(usual int) (net.Listener, error) {
	if usual > 0 {
		if connection, err := net.DialTimeout("tcp", address(usual), 200*time.Millisecond); err == nil {
			connection.Close()
		} else if listener, err := net.Listen("tcp", address(usual)); err == nil {
			return listener, nil
		}
	}
	return net.Listen("tcp", address(0))
}

func freePort(usual int) (int, error) {
	listener, err := listen(usual)
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func address(port int) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}
