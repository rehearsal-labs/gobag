package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
	newFolderPrefix = "gobag-new-"
	runFolderPrefix = "gobag-run-"
	lockName        = "lock"
	postgresData    = "postgres"
	valkeyData      = "valkey"
	// Postgres itself gives its processes five seconds to stop at once before it kills them, and
	// then gives its shared memory back. Gobag waits longer than that before it kills Postgres.
	stopLimit = 10 * time.Second
	issues    = "https://github.com/rehearsal-labs/gobag/issues"
)

// quitSignals holds how each program that Gobag starts is stopped. The data is thrown away, so
// Postgres may stop at once with SIGQUIT and skip its checkpoint, but it needs the moment to give
// its shared memory back. Valkey holds nothing outside its folder. SIGKILL stops it at once even
// when it is stuck in a script or a test has set a password.
var quitSignals = map[string]syscall.Signal{"postgres": syscall.SIGQUIT, "valkey-server": syscall.SIGKILL, "initdb": syscall.SIGTERM}

type server struct {
	name      string
	program   string
	arguments func(port int) []string
	ready     func(s *server) bool
	command   *exec.Cmd
	exited    chan struct{}
	port      int
	log       string
	reported  bool
}

type services struct {
	bundle    string
	folder    string
	lock      *os.File
	watcher   *exec.Cmd
	pipe      *os.File
	command   *exec.Cmd     // is the starter until release
	exited    chan struct{} // is closed when the command has ended
	settings  *os.File      // is what the starter waits for
	ended     chan struct{} // gets one value for each server that ends
	postgres  *server
	valkey    *server
	s3        *http.Server
	s3Port    int
	kafka     *kfake.Cluster
	kafkaPort int
}

// start starts the four services. With usual set, each takes its usual port when that port is free.
// A command gets its process now, and begins when release lets it.
func start(usual bool, command []string) (*services, error) {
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
	started, err := prepare(executable)
	if err != nil {
		return nil, err
	}
	bundle := started.bundle
	ports := [4]int{}
	if usual {
		ports = [4]int{5432, 6379, 9000, 9092}
	}

	data := filepath.Join(started.folder, postgresData)
	started.postgres = &server{name: "Postgres", program: postgresProgram(bundle),
		ready: func(s *server) bool { return postgresReady(data) && postgresListens(s) },
		arguments: func(port int) []string {
			return []string{"-D", data, "-p", strconv.Itoa(port),
				"-c", "listen_addresses=" + strings.Join(loopbacks(), ","), "-c", "unix_socket_directories=",
				"-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off",
				// The processes that Postgres starts show this name in place of a command line.
				"-c", "cluster_name=" + filepath.Base(started.folder)}
		}}
	postgresStarted := make(chan error, 1)
	go func() { postgresStarted <- started.startPostgres(data, ports[0]) }()
	var commandError error
	if len(command) > 0 {
		commandError = started.startCommand(command)
	}

	// Both servers name a folder inside the run folder in their command line. That proves later
	// that a leftover process is this run's.
	valkeyFolder := filepath.Join(started.folder, valkeyData)
	started.valkey = &server{name: "Valkey", program: filepath.Join(bundle, "valkey-server"),
		ready: valkeyReady,
		arguments: func(port int) []string {
			return append([]string{"--port", strconv.Itoa(port), "--save", "", "--appendonly", "no",
				"--dir", valkeyFolder, "--set-proc-title", "no", "--bind"}, loopbacks()...)
		}}
	valkeyError := os.Mkdir(valkeyFolder, 0o700)
	if valkeyError == nil {
		valkeyError = started.valkey.launch(started.folder, ports[1])
	}

	s3Listener, s3Error := listen(ports[2])
	if s3Error == nil {
		started.s3Port = s3Listener.Addr().(*net.TCPAddr).Port
		// Buckets are created on first use, so tests need no setup step.
		faker := gofakes3.New(s3mem.New(), gofakes3.WithAutoBucket(true), gofakes3.WithLogger(gofakes3.DiscardLog()))
		started.s3 = &http.Server{Handler: refuseUnsupported(faker.Server()), ErrorLog: silent}
		go started.s3.Serve(s3Listener)
	}

	kafkaListener, kafkaError := listen(ports[3])
	if kafkaError == nil {
		started.kafkaPort = kafkaListener.Addr().(*net.TCPAddr).Port
		// One partition per new topic, as in Kafka's own default, keeps messages in order.
		started.kafka, kafkaError = kfake.NewCluster(kfake.NumBrokers(1), kfake.AllowAutoTopicCreation(), kfake.DefaultNumPartitions(1),
			kfake.ListenFn(func(string, string) (net.Listener, error) { return kafkaListener, nil }))
	}

	if err := errors.Join(<-postgresStarted, commandError, valkeyError, portError("S3", s3Error), portError("Kafka", kafkaError)); err != nil {
		started.stop()
		return nil, err
	}
	for _, one := range []*server{started.postgres, started.valkey} {
		go func() { <-one.exited; started.ended <- struct{}{} }()
	}
	return started, nil
}

// startPostgres starts Postgres on a copy of the template. On macOS the template is still being
// checked meanwhile. When it proves to be damaged, nothing has used this Postgres yet, and another
// one takes its place.
func (s *services) startPostgres(data string, usual int) error {
	check, err := createData(s.bundle, filepath.Dir(s.folder), data, false)
	if err != nil {
		return err
	}
	err = s.postgres.launch(s.folder, usual)
	if check() == nil {
		return err
	}
	if err := s.postgres.stop(); err != nil {
		return err
	}
	reclaimMemory(s.bundle, s.folder)
	os.RemoveAll(data)
	if _, err := createData(s.bundle, filepath.Dir(s.folder), data, true); err != nil {
		return err
	}
	return s.postgres.launch(s.folder, usual)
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

// stop stops the four services and deletes the run folder. When it cannot, it tells the person,
// and the watcher tries again after Gobag has ended.
func (s *services) stop() bool {
	if s.settings != nil {
		// The command has not begun. Its process only waits.
		s.command.Process.Kill()
		<-s.exited
		s.settings.Close()
	}
	standIns := make(chan struct{})
	go func() {
		defer close(standIns)
		if s.s3 != nil {
			s.s3.Close()
		}
		if s.kafka != nil {
			s.kafka.Close()
		}
	}()
	select {
	case <-standIns:
	case <-time.After(5 * time.Second):
		// They run inside Gobag, so they are gone at the latest when Gobag ends.
	}
	err := errors.Join(s.postgres.stop(), s.valkey.stop())
	reclaimMemory(s.bundle, s.folder)
	if left := os.RemoveAll(s.folder); left != nil {
		err = errors.Join(err, fmt.Errorf("Gobag could not delete %s: %v\nDelete that folder by hand.", s.folder, left))
	}
	s.lock.Close()
	if err == nil {
		fmt.Fprintln(s.pipe, finished)
	} else {
		fmt.Fprintln(os.Stderr, err)
	}
	s.pipe.Close()
	gone := make(chan struct{})
	go func() { s.watcher.Wait(); close(gone) }()
	select {
	case <-gone:
	case <-time.After(time.Second):
	}
	return err == nil
}

// reportEnded tells the person about each server that ended by itself since the last call.
func (s *services) reportEnded() {
	for _, one := range []*server{s.postgres, s.valkey} {
		if one.hasEnded() && !one.reported {
			one.reported = true
			fmt.Fprintf(os.Stderr, "%s stopped during the run (%v). The end of its log:\n%s\nRun Gobag again. If %s stops the same way, report these lines at %s.\n",
				one.name, one.command.ProcessState, one.endOfLog(), one.name, issues)
		}
	}
}

// reclaimMemory gives back the shared memory and semaphores of a Postgres that was killed before it
// could do so itself. They belong to no process, so nothing else frees them before the next restart
// of the computer, and macOS has only 32 pieces of one kind for all programs. Postgres deletes its
// record of itself after everything else, so a record without a server means that something is left.
func reclaimMemory(bundle, folder string) {
	data := filepath.Join(folder, postgresData)
	record := filepath.Join(data, "postmaster.pid")
	if _, err := os.Lstat(record); err != nil {
		return
	}
	// A query can run on without its server.
	endServers(folder, "postgres")
	limit, cancel := context.WithTimeout(context.Background(), stopLimit)
	defer cancel()
	for ; limit.Err() == nil; time.Sleep(50 * time.Millisecond) {
		// Another program may have the process id in the record by now.
		os.Remove(record)
		// Postgres clears up after a predecessor in the same folder before it checks whether it
		// could start there. It refuses for as long as any process still uses the memory.
		err := exec.CommandContext(limit, postgresProgram(bundle), "--check", "-D", data).Run()
		if refused := (*exec.ExitError)(nil); !errors.As(err, &refused) {
			return
		}
	}
}

func postgresProgram(bundle string) string {
	return filepath.Join(bundle, "postgres", "bin", "postgres")
}

// prepare cleans up after runs that nothing else cleaned up, starts this run's watcher and makes
// this run's folder.
func prepare(executable string) (*services, error) {
	// The servers' command lines hold the real path, so leftovers are looked up by the real path too.
	temporary, err := filepath.Abs(os.TempDir())
	if err != nil {
		return nil, fmt.Errorf("Gobag could not find the temporary folder: %v\nCheck TMPDIR, then run Gobag again.", err)
	}
	if realPath, err := filepath.EvalSymlinks(temporary); err == nil {
		temporary = realPath
	}
	bundle := filepath.Dir(executable)
	removeLeftovers(bundle, temporary)

	started := &services{ended: make(chan struct{}, 2), bundle: bundle,
		folder: filepath.Join(temporary, runFolderPrefix+strconv.FormatUint(rand.Uint64(), 36))}
	if err := started.startWatcher(executable); err != nil {
		return nil, fmt.Errorf("Gobag could not start the process that cleans up after it: %v\nRun Gobag again.", err)
	}
	folder := unnamed(started.folder)
	err = os.Mkdir(folder, 0o700)
	if err == nil {
		started.lock, err = lockFile(filepath.Join(folder, lockName), time.Second)
	}
	if err == nil {
		err = os.Rename(folder, started.folder)
	}
	if err != nil {
		// The watcher deletes what there is.
		started.pipe.Close()
		return nil, fmt.Errorf("Gobag could not create its folder in %s: %v\nCheck that the folder can be written and has free space, then run Gobag again.", temporary, err)
	}
	return started, nil
}

// unnamed is what a run's folder is called until its lock is held.
func unnamed(folder string) string {
	return filepath.Join(filepath.Dir(folder), newFolderPrefix+strings.TrimPrefix(filepath.Base(folder), runFolderPrefix))
}

// lockFile takes a lock, and tries for as long as the wait says when another process holds it.
func lockFile(path string, wait time.Duration) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(wait); ; time.Sleep(10 * time.Millisecond) {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return file, nil
		}
		if (err != syscall.EWOULDBLOCK && err != syscall.EINTR) || time.Now().After(deadline) {
			file.Close()
			return nil, fmt.Errorf("could not lock %s: %w", path, err)
		}
	}
}

// removeLeftovers cleans up after runs whose Gobag and watcher were both killed.
func removeLeftovers(bundle, temporary string) {
	for _, folder := range entries(temporary, runFolderPrefix) {
		if !isOwnFolder(folder) {
			continue
		}
		// A folder with a run name always has a lock file. Without one, it is not Gobag's.
		if info, err := os.Lstat(filepath.Join(folder, lockName)); err != nil || !info.Mode().IsRegular() {
			continue
		}
		if lock, err := lockFile(filepath.Join(folder, lockName), 0); err == nil {
			clean(bundle, folder)
			lock.Close()
		}
	}
	// A Gobag killed before its folder got a run name leaves it behind with no server in it. A
	// starting Gobag renames its folder within a moment, so one that is a minute old is abandoned.
	for _, folder := range entries(temporary, newFolderPrefix) {
		if info, err := os.Lstat(folder); err == nil && isOwnFolder(folder) && time.Since(info.ModTime()) > time.Minute {
			os.RemoveAll(folder)
		}
	}
}

// entries lists the paths in a folder whose names start with the prefix.
func entries(folder, prefix string) []string {
	var paths []string
	found, _ := os.ReadDir(folder)
	for _, entry := range found {
		if strings.HasPrefix(entry.Name(), prefix) {
			paths = append(paths, filepath.Join(folder, entry.Name()))
		}
	}
	return paths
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

// launch starts a server and waits until it answers. When the server exits first, another
// program probably took the port in the meantime, so it tries again on a new one. A server that
// runs but does not answer within a minute would not do so on another port either.
func (s *server) launch(folder string, usual int) error {
	s.log = filepath.Join(folder, strings.ToLower(s.name)+".log")
	log, err := os.OpenFile(s.log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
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
		s.command.SysProcAttr = serverAttributes(quitSignals[filepath.Base(s.program)])
		if err := s.command.Start(); err != nil {
			return fmt.Errorf("Gobag could not start %s: %v\nInstall gobag again.", s.name, err)
		}
		go func(command *exec.Cmd, exited chan struct{}) { command.Wait(); close(exited) }(s.command, s.exited)
		if s.answered() {
			return nil
		}
		lostPort := s.hasEnded()
		if err := s.stop(); err != nil {
			return err
		}
		if !lostPort {
			break
		}
	}
	return fmt.Errorf("%s did not start. The end of its log:\n%s\nRun Gobag again. If %s fails the same way, report these lines at %s.",
		s.name, s.endOfLog(), s.name, issues)
}

func (s *server) endOfLog() string {
	content, _ := os.ReadFile(s.log)
	lines := strings.Split(strings.TrimSpace(string(content)), "\n")
	return strings.Join(lines[max(0, len(lines)-15):], "\n")
}

func (s *server) hasEnded() bool {
	select {
	case <-s.exited:
		return true
	default:
		return false
	}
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

// stop asks the server to stop, and kills it when it does not. The signal goes to its process
// group, because Valkey forks to save its data when a test asks it to.
func (s *server) stop() error {
	// A program that could not be started has no process.
	if s == nil || s.command == nil || s.command.Process == nil || s.hasEnded() {
		return nil
	}
	for _, signal := range []syscall.Signal{quitSignals[filepath.Base(s.program)], syscall.SIGKILL} {
		syscall.Kill(-s.command.Process.Pid, signal)
		select {
		case <-s.exited:
			return nil
		case <-time.After(stopLimit):
		}
	}
	return fmt.Errorf("Gobag could not stop %s. Its process id is %d.", s.name, s.command.Process.Pid)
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

// listen opens the usual port when no program has it, and a free port otherwise.
func listen(usual int) (net.Listener, error) {
	if usual > 0 {
		if listener, err := listenOn(usual); err == nil {
			return listener, nil
		}
	}
	// The system finds a port that is free on 127.0.0.1, and another program can have it on ::1.
	for attempt := 1; ; attempt++ {
		listener, err := listenOn(0)
		if err == nil || attempt == 10 {
			return listener, err
		}
	}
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
