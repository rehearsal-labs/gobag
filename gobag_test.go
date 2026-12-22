package main

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The tests run the built bundle. The command they give to gobag run is this test binary again,
// in a helper mode chosen by GOBAG_HELPER, so it checks the services from inside the command.

var bundled, home string

var addressPattern = regexp.MustCompile(`127\.0\.0\.1:(\d+)`)

func TestMain(m *testing.M) {
	if mode := os.Getenv("GOBAG_HELPER"); mode != "" {
		os.Exit(helper(mode))
	}
	platform := runtime.GOOS + "-" + strings.Replace(runtime.GOARCH, "amd64", "x64", 1)
	bundled, _ = filepath.Abs(filepath.Join("build", platform, "gobag"))
	built, err := os.Stat(bundled)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Build the bundle first with scripts/bundle.sh.")
		os.Exit(1)
	}
	// The tests would pass on an old binary and say nothing about the code as it is now.
	sources, _ := filepath.Glob("*.go")
	for _, source := range append(sources, "go.mod") {
		if info, err := os.Stat(source); err == nil && !strings.HasSuffix(source, "_test.go") && info.ModTime().After(built.ModTime()) {
			fmt.Fprintf(os.Stderr, "%s changed after the bundle was built. Build it again with scripts/bundle.sh.\n", source)
			os.Exit(1)
		}
	}
	// A fresh cache folder makes the first test create the Postgres template, as a first run does.
	home, _ = os.MkdirTemp("", "test-home-")
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// gobag prepares a Gobag command with its own temporary folder, so leftovers can be counted, and its
// own process group, so a signal the test sends reaches Gobag alone, as a kill from elsewhere does.
func gobag(temporary string, environment []string, arguments ...string) *exec.Cmd {
	command := exec.Command(bundled, arguments...)
	command.Env = append(os.Environ(), "HOME="+home, "XDG_CACHE_HOME=", "TMPDIR="+temporary)
	command.Env = append(command.Env, environment...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return command
}

// temporaryFolder is a test's own folder under its real path, the path Gobag's servers are started with.
func temporaryFolder(t *testing.T) string {
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// When a test fails with servers still running, nothing else would stop them.
	t.Cleanup(func() {
		for _, one := range naming(folder) {
			syscall.Kill(one.pid, syscall.SIGKILL)
		}
	})
	return folder
}

// naming finds the processes whose command line names a path inside the folder.
func naming(folder string) []process {
	return slices.DeleteFunc(processes(), func(one process) bool {
		return !strings.Contains(strings.Join(arguments(one.pid), " "), folder+string(filepath.Separator))
	})
}

// within waits until something is true.
func within(limit time.Duration, isTrue func() bool) bool {
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if isTrue() {
			return true
		}
	}
	return isTrue()
}

// stopAtEnd lets a Gobag that a failed test left running stop its services, as a kill from elsewhere would.
func stopAtEnd(t *testing.T, command *exec.Cmd) {
	t.Cleanup(func() {
		if command.ProcessState != nil {
			return
		}
		command.Process.Signal(syscall.SIGTERM)
		ended := make(chan struct{})
		go func() { command.Wait(); close(ended) }()
		select {
		case <-ended:
		case <-time.After(15 * time.Second):
			command.Process.Kill()
			<-ended
		}
	})
}

func helperCommand(temporary, mode string, environment ...string) *exec.Cmd {
	self, _ := os.Executable()
	return gobag(temporary, append(environment, "GOBAG_HELPER="+mode), "run", "--", self, "-test.run=^$")
}

func TestDemo(t *testing.T) {
	output, err := gobag(temporaryFolder(t), nil, "demo").CombinedOutput()
	if err != nil {
		t.Fatalf("demo failed: %v\n%s", err, output)
	}
	for _, line := range []string{"Postgres   real engine", "Valkey     real engine", "S3         stand-in (gofakes3)", "Kafka      stand-in (kfake)"} {
		if !strings.Contains(string(output), line) {
			t.Errorf("demo output lacks %q:\n%s", line, output)
		}
	}
}

func TestDemoStopsEverythingWhenItsOutputIsClosed(t *testing.T) {
	temporary := temporaryFolder(t)
	command := gobag(temporary, nil, "demo")
	stdout, _ := command.StdoutPipe()
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	stopAtEnd(t, command)
	// What gobag demo | head -1 does: read one line, then close the pipe.
	bufio.NewReader(stdout).ReadString('\n')
	stdout.Close()
	command.Wait()
	expectNoLeftovers(t, temporary)
}

func TestRunPassesAddressesAndExitCode(t *testing.T) {
	for _, code := range []int{0, 7} {
		temporary := temporaryFolder(t)
		command := helperCommand(temporary, "check", "GOBAG_HELPER_EXIT="+strconv.Itoa(code), "AWS_REGION=eu-west-1")
		output, _ := command.CombinedOutput()
		if command.ProcessState.ExitCode() != code {
			t.Fatalf("exit code %d, want %d:\n%s", command.ProcessState.ExitCode(), code, output)
		}
		expectNoLeftovers(t, temporary)
	}
}

func TestRunStopsEverythingAfterSignals(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		temporary := temporaryFolder(t)
		command, servers, _ := startWaiting(t, temporary)
		// A server that does not react cannot hold up the end.
		syscall.Kill(servers[1].pid, syscall.SIGSTOP)
		began := time.Now()
		command.Process.Signal(signal)
		command.Wait()
		if code, took := command.ProcessState.ExitCode(), time.Since(began); code != 128+int(signal) || took > 5*time.Second {
			t.Errorf("after %v Gobag ended with exit code %d in %v, want %d at once", signal, code, took, 128+int(signal))
		}
		expectNoLeftovers(t, temporary)
	}
}

func TestTwoRunsAtOnce(t *testing.T) {
	marks := t.TempDir()
	first := helperCommand(temporaryFolder(t), "together", "GOBAG_HELPER_MARK="+marks)
	second := helperCommand(temporaryFolder(t), "together", "GOBAG_HELPER_MARK="+marks)
	results := make(chan error, 2)
	for _, command := range []*exec.Cmd{first, second} {
		go func() {
			output, err := command.CombinedOutput()
			if err != nil {
				err = fmt.Errorf("%v\n%s", err, output)
			}
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}

// The watcher cleans up after a kill of Gobag, wherever in the start it lands. SIGQUIT ends Gobag
// inside Go's own runtime, as a panic does.
func TestHardKillLeavesNothing(t *testing.T) {
	runQuietly(t, temporaryFolder(t)) // creates the template
	var kills sync.WaitGroup
	limit := make(chan struct{}, 6)
	for index := range 30 {
		temporary, marks, own := temporaryFolder(t), t.TempDir(), "HOME="+home
		if index%3 == 0 {
			own = "HOME=" + t.TempDir() // kills Postgres's first set-up
		}
		kills.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			gobag := treeCommand(temporary, marks)
			gobag.Env = append(gobag.Env, own)
			if err := gobag.Start(); err != nil {
				t.Error(err)
				return
			}
			// The first half lands in the start, the other half once the whole command runs.
			if time.Sleep(time.Duration(index) * 4 * time.Millisecond); index >= 15 {
				within(time.Minute, func() bool { return len(entries(marks, "ready-")) == 2 })
			}
			gobag.Process.Signal([]syscall.Signal{syscall.SIGKILL, syscall.SIGQUIT}[index%2])
			gobag.Wait()
			expectNoLeftovers(t, temporary)
			for _, ready := range entries(marks, "ready-") {
				pid, _ := strconv.Atoi(strings.TrimPrefix(filepath.Base(ready), "ready-"))
				if one := processOf(pid); slices.Contains(processes(), one) {
					t.Errorf("kill %d: process %d of the command still runs", index, pid)
				}
			}
			runQuietly(t, temporary, own)
		})
	}
	kills.Wait()
}

// The test takes Gobag's place, so that the watcher can get a shorter grace.
func TestWatcherKillsACommandThatIgnoresTheStop(t *testing.T) {
	reader, writer, _ := os.Pipe()
	mark := filepath.Join(t.TempDir(), "mark")
	folder := filepath.Join(temporaryFolder(t), runFolderPrefix+"test")
	watcher := exec.Command(bundled, internalArgument, watcherRole, folder, "200ms")
	watcher.ExtraFiles = []*os.File{reader}
	self, _ := os.Executable()
	command := exec.Command(bundled, internalArgument, starterRole, self, "-test.run=^$")
	command.Env = append(os.Environ(), "GOBAG_HELPER=stubborn", "GOBAG_HELPER_MARK="+mark)
	settings, release, _ := os.Pipe()
	command.ExtraFiles = []*os.File{writer, settings}
	fmt.Fprintln(release, released)
	for _, one := range []*exec.Cmd{watcher, command} {
		if err := one.Start(); err != nil {
			t.Fatal(err)
		}
		stopAtEnd(t, one)
	}
	if !within(time.Minute, func() bool { _, err := os.Stat(mark); return err == nil }) {
		t.Fatal("the command did not start")
	}
	reader.Close()
	writer.Close()
	command.Wait()
	if status := command.ProcessState.Sys().(syscall.WaitStatus); status.Signal() != syscall.SIGKILL {
		t.Errorf("the command ended with %v, want a kill", command.ProcessState)
	}
	watcher.Wait()

	// A person who types the internal word gets an answer instead of a watcher.
	if output, err := exec.Command(bundled, internalArgument, watcherRole, folder, "1s").CombinedOutput(); err == nil || !strings.Contains(string(output), "gobag --help") {
		t.Errorf("typed by a person, internal answered %v: %s", err, output)
	}
}

func TestNextStartCleansUpWhenTheWatcherWasKilledToo(t *testing.T) {
	temporary := temporaryFolder(t)
	command, _, _ := startWaiting(t, temporary)
	folder := entries(temporary, runFolderPrefix)[0]
	for _, one := range naming(temporary) {
		if one.name == "gobag" && one.pid != command.Process.Pid {
			syscall.Kill(one.pid, syscall.SIGKILL)
		}
	}
	command.Process.Kill()
	command.Wait()
	if _, err := os.Stat(folder); err != nil {
		t.Fatalf("without its watcher, a killed Gobag should leave its folder: %v", err)
	}
	// The command line of another program may name a file in the folder too.
	log := filepath.Join(temporary, "kept.log")
	os.WriteFile(log, nil, 0o600)
	os.Link(log, filepath.Join(folder, "kept.log"))
	foreign := exec.Command("tail", "-f", filepath.Join(folder, "kept.log"))
	if err := foreign.Start(); err != nil {
		t.Fatal(err)
	}
	foreignEnded := make(chan struct{})
	go func() { foreign.Wait(); close(foreignEnded) }()

	// Other programs' files and folders whose names only look like a run folder.
	file := filepath.Join(temporary, runFolderPrefix+"output.log")
	os.WriteFile(file, []byte("kept"), 0o600)
	shared := filepath.Join(temporary, runFolderPrefix+"shared")
	os.Mkdir(shared, 0o755)
	os.WriteFile(filepath.Join(shared, lockName), nil, 0o600)

	if output, err := gobag(temporary, nil, "run", "--", "true").CombinedOutput(); err != nil {
		t.Fatalf("next run failed: %v\n%s", err, output)
	}
	for _, path := range []string{file, filepath.Join(shared, lockName)} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("the next run deleted %s, which is not Gobag's", path)
		}
	}
	select {
	case <-foreignEnded:
		t.Error("the next run stopped a process that was not a Gobag server")
	default:
	}
	foreign.Process.Kill()
	<-foreignEnded
	os.Remove(file)
	os.RemoveAll(shared)
	expectNoLeftovers(t, temporary)
}

func TestUp(t *testing.T) {
	usual := []int{5432, 6379, 9000, 9092}
	// Ctrl-C is the way to end up. A signal from elsewhere is reported as that signal.
	for signal, want := range map[syscall.Signal]int{syscall.SIGINT: 0, syscall.SIGTERM: 128 + int(syscall.SIGTERM)} {
		temporary := temporaryFolder(t)
		taken := make([]bool, len(usual))
		for index, port := range usual {
			taken[index] = answers(port)
		}
		command := gobag(temporary, nil, "up")
		stdout, _ := command.StdoutPipe()
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		stopAtEnd(t, command)
		var ports []int
		for lines := bufio.NewScanner(stdout); len(ports) < 4 && lines.Scan(); {
			if match := addressPattern.FindStringSubmatch(lines.Text()); match != nil {
				port, _ := strconv.Atoi(match[1])
				ports = append(ports, port)
			}
		}
		if len(ports) != 4 {
			t.Fatalf("up printed %d addresses, want 4", len(ports))
		}
		for index, port := range ports {
			if taken[index] == (port == usual[index]) {
				t.Errorf("port %d was taken: %v, but up chose %d", usual[index], taken[index], port)
			}
		}
		if err := checkServices(ports); err != nil {
			t.Error(err)
		}
		command.Process.Signal(signal)
		command.Wait()
		if code := command.ProcessState.ExitCode(); code != want {
			t.Errorf("after %v, up ended with exit code %d, want %d", signal, code, want)
		}
		expectNoLeftovers(t, temporary)
	}
}

// treeCommand runs a shell with a child that has a child in another session, without a terminal.
func treeCommand(temporary, marks string) *exec.Cmd {
	self, _ := os.Executable()
	command := gobag(temporary, []string{"GOBAG_HELPER=signals", "GOBAG_HELPER_MARK=" + marks, "SELF=" + self},
		"run", "--", "sh", "-c", `"$SELF" -test.run='^$'; true`)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return command
}

func expectOneSignalEach(t *testing.T, marks string, signal syscall.Signal) {
	t.Helper()
	within(5*time.Second, func() bool { return len(entries(marks, "got-")) == 2 })
	time.Sleep(200 * time.Millisecond)
	for _, ready := range entries(marks, "ready-") {
		got, _ := os.ReadFile(strings.Replace(ready, "ready-", "got-", 1))
		if string(got) != signal.String()+" " {
			t.Errorf("a process of the command got %q, want one %v", got, signal)
		}
	}
}

func TestStopSignalReachesTheWholeCommand(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		temporary, marks := temporaryFolder(t), t.TempDir()
		command := treeCommand(temporary, marks)
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		stopAtEnd(t, command)
		if !within(time.Minute, func() bool { return len(entries(marks, "ready-")) == 2 }) {
			t.Fatal("the command did not start")
		}
		command.Process.Signal(signal)
		command.Wait()
		expectOneSignalEach(t, marks, signal)
		expectNoLeftovers(t, temporary)
	}
}

// A person works in a shell in a terminal: the command reads what they type, Ctrl-Z and fg work,
// and one Ctrl-C arrives once.
func TestTerminal(t *testing.T) {
	temporary, marks := temporaryFolder(t), t.TempDir()
	self, _ := os.Executable()
	shell := exec.Command("bash", "--norc", "--noprofile", "-i")
	shell.Env = gobag(temporary, []string{"GOBAG=" + bundled, "SELF=" + self, "GOBAG_HELPER_MARK=" + marks, "TERM=dumb"}).Env
	screen, terminal := openTerminal(t)
	shell.Stdin, shell.Stdout, shell.Stderr = terminal, terminal, terminal
	shell.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := shell.Start(); err != nil {
		t.Fatal(err)
	}
	stopAtEnd(t, shell)
	terminal.Close()

	var mutex sync.Mutex
	shown, seen := "", 0
	go func() {
		block := make([]byte, 4096)
		for count, err := screen.Read(block); err == nil; count, err = screen.Read(block) {
			mutex.Lock()
			shown += string(block[:count])
			mutex.Unlock()
		}
	}()
	expect := func(text string) {
		t.Helper()
		found := within(20*time.Second, func() bool {
			mutex.Lock()
			defer mutex.Unlock()
			at := strings.Index(shown[seen:], text)
			seen += max(0, at)
			return at >= 0
		})
		if !found {
			t.Fatalf("the terminal does not show %q:\n%s", text, shown)
		}
	}
	for _, step := range []struct{ typed, shown string }{
		{`GOBAG_HELPER=terminal "$GOBAG" run -- "$SELF" -test.run='^$'` + "\n", "listening"},
		{"hello\n", "heard hello"},
		{"\x1a", "Stopped"},
		{"fg\n", "run"},
		{"again\n", "heard again"},
		{"\x03", "interrupts: 1"},
		{"echo code $?\n", "code 3"},
	} {
		screen.WriteString(step.typed)
		expect(step.shown)
	}

	// In a terminal, a signal from elsewhere has to reach the whole command too.
	screen.WriteString(`GOBAG_HELPER=signals "$GOBAG" run -- sh -c '"$SELF" -test.run="^$"; true'` + "\n")
	if !within(20*time.Second, func() bool { return len(entries(marks, "ready-")) == 2 }) {
		t.Fatal("the second command did not start")
	}
	for _, one := range naming(temporary) {
		if one.name == "gobag" {
			syscall.Kill(one.parent, syscall.SIGTERM)
		}
	}
	expectOneSignalEach(t, marks, syscall.SIGTERM)
	screen.WriteString("echo code $?\n")
	expect("code 143")
	screen.WriteString("exit\n")
	expectNoLeftovers(t, temporary)
}

// openTerminal opens a pseudo-terminal: what a terminal window holds, and what a shell in it gets.
func openTerminal(t *testing.T) (*os.File, *os.File) {
	screen, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { screen.Close() })
	control := func(request uintptr, argument unsafe.Pointer) {
		if _, _, failure := syscall.Syscall(syscall.SYS_IOCTL, screen.Fd(), request, uintptr(argument)); failure != 0 {
			t.Fatal(failure)
		}
	}
	name := make([]byte, 128)
	if runtime.GOOS == "darwin" {
		control(0x20007454, nil)                      // TIOCPTYGRANT
		control(0x20007452, nil)                      // TIOCPTYUNLK
		control(0x40807453, unsafe.Pointer(&name[0])) // TIOCPTYGNAME
	} else {
		var number, locked int32
		control(0x40045431, unsafe.Pointer(&locked)) // TIOCSPTLCK
		control(0x80045430, unsafe.Pointer(&number)) // TIOCGPTN
		name = []byte(fmt.Sprintf("/dev/pts/%d", number))
	}
	terminal, err := os.OpenFile(string(bytes.TrimRight(name, "\x00")), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	return screen, terminal
}

func TestServerThatDiesIsReported(t *testing.T) {
	// up stops everything and fails.
	temporary := temporaryFolder(t)
	command := gobag(temporary, nil, "up")
	errors := &bytes.Buffer{}
	command.Stderr = errors
	stdout, _ := command.StdoutPipe()
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	stopAtEnd(t, command)
	for lines := bufio.NewScanner(stdout); lines.Scan() && !strings.Contains(lines.Text(), "Press Ctrl-C"); {
	}
	kill := func(name string) {
		for _, one := range serversOf(entries(temporary, runFolderPrefix)[0]) {
			if one.name == name {
				syscall.Kill(one.pid, syscall.SIGKILL)
			}
		}
	}
	kill("valkey-server")
	command.Wait()
	if code := command.ProcessState.ExitCode(); code != 1 || !strings.Contains(errors.String(), "Valkey stopped during the run (signal: killed)") ||
		!strings.Contains(errors.String(), "Ready to accept connections") {
		t.Errorf("up ended with exit code %d and said:\n%s", code, errors)
	}
	expectNoLeftovers(t, temporary)

	// run keeps the command's exit code.
	command, servers, mark := startWaiting(t, temporary)
	syscall.Kill(servers[0].pid, syscall.SIGKILL)
	reported := within(5*time.Second, func() bool {
		said, _ := os.ReadFile(mark + ".errors")
		return strings.Contains(string(said), "Postgres stopped during the run (signal: killed)")
	})
	os.Remove(mark)
	command.Wait()
	if code := command.ProcessState.ExitCode(); code != 7 || !reported {
		t.Errorf("run ended with exit code %d, want 7, and reported the end of Postgres: %v", code, reported)
	}
	expectNoLeftovers(t, temporary)

	// demo fails, although the server may have passed its check. Gobag is held still meanwhile, so
	// that the demo cannot end first.
	command = gobag(temporary, nil, "demo")
	stdout, _ = command.StdoutPipe()
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	stopAtEnd(t, command)
	output := bufio.NewReader(stdout)
	output.ReadString('\n')
	command.Process.Signal(syscall.SIGSTOP)
	kill("valkey-server")
	command.Process.Signal(syscall.SIGCONT)
	table, _ := io.ReadAll(output)
	command.Wait()
	if code := command.ProcessState.ExitCode(); code != 1 || !strings.Contains(string(table), "failed: Valkey stopped") {
		t.Errorf("demo ended with exit code %d and said:\n%s", code, table)
	}
	expectNoLeftovers(t, temporary)
}

// TestKilledPostgresLeavesNothing kills Postgres as the system does when memory runs out, while one
// query holds shared memory and another would run on without its server. Gobag cleans up when it
// lives, and its watcher when it is killed too.
func TestKilledPostgresLeavesNothing(t *testing.T) {
	for _, gobagToo := range []bool{false, true} {
		temporary := temporaryFolder(t)
		command, servers, mark := startWaiting(t, temporary)
		data := filepath.Join(entries(temporary, runFolderPrefix)[0], postgresData)
		status, _ := os.ReadFile(filepath.Join(data, "postmaster.pid"))
		port, _ := strconv.Atoi(strings.Split(string(status), "\n")[3])
		go postgres(port, "set debug_parallel_query = on; select pg_sleep(60)")
		go postgres(port, "do $$ begin loop end loop; end $$")
		var rows [][]string
		if !within(10*time.Second, func() bool {
			rows, _ = postgres(port, "select pid from pg_stat_activity where pid <> pg_backend_pid() and (backend_type = 'parallel worker' or state = 'active') order by query like 'do%'")
			return len(rows) == 3
		}) {
			t.Fatalf("found the queries %v, want one with a parallel worker and one that never ends", rows)
		}
		left := memoryOf(t, data)
		endless, _ := strconv.Atoi(rows[2][0])
		syscall.Kill(servers[0].pid, syscall.SIGKILL)
		for _, row := range rows[:2] {
			pid, _ := strconv.Atoi(row[0])
			syscall.Kill(pid, syscall.SIGKILL)
		}
		if gobagToo {
			command.Process.Kill()
		}
		os.Remove(mark)
		command.Wait()
		expectNoLeftovers(t, temporary)
		if still := left(); len(still) > 0 || syscall.Kill(endless, 0) == nil {
			t.Errorf("with Gobag killed too: %v, the memory %v is still there, and a query still runs: %v", gobagToo, still, syscall.Kill(endless, 0) == nil)
			syscall.Kill(endless, syscall.SIGKILL)
		}
	}
}

// TestInterruptedSetUpLeavesNothing stops Gobag, initdb and the Postgres that initdb runs with one
// signal, as Ctrl-C and a closed terminal do, while that Postgres holds shared memory.
func TestInterruptedSetUpLeavesNothing(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		temporary := temporaryFolder(t)
		command := gobag(temporary, []string{"HOME=" + t.TempDir()}, "run", "--", "true")
		command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		stopAtEnd(t, command)
		data := func(name string) string {
			return filepath.Join(append(entries(temporary, runFolderPrefix), "")[0], postgresData, name)
		}
		if !within(time.Minute, func() bool {
			syscall.Kill(-command.Process.Pid, syscall.SIGSTOP)
			status, _ := os.ReadFile(data("postmaster.pid"))
			if _, err := os.Stat(data("base/1/1259")); err == nil && strings.Count(string(status), "\n") > 6 {
				return true
			}
			syscall.Kill(-command.Process.Pid, syscall.SIGCONT)
			return false
		}) {
			t.Fatal("the set-up did not start within a minute")
		}
		left := memoryOf(t, data(""))
		syscall.Kill(-command.Process.Pid, signal)
		syscall.Kill(-command.Process.Pid, syscall.SIGCONT)
		command.Wait()
		expectNoLeftovers(t, temporary)
		if still := left(); len(still) > 0 {
			t.Errorf("the memory %v is still there after %v", still, signal)
		}
	}
}

// memoryOf looks up what a running Postgres holds outside its processes and returns a function that
// lists what of it is still there: the segment named in its record, the objects that this segment
// leads to, and on macOS its semaphores.
func memoryOf(t *testing.T, data string) func() []string {
	t.Helper()
	status, _ := os.ReadFile(filepath.Join(data, "postmaster.pid"))
	var key, segment int
	fmt.Sscan(strings.Split(string(status), "\n")[6], &key, &segment)
	header, err := unix.SysvShmAttach(segment, 0, unix.SHM_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	objects := []uint32{binary.LittleEndian.Uint32(header[24:])}
	unix.SysvShmDetach(header)
	control := sharedObject(objects[0])
	if len(control) < 16 {
		t.Fatal("Postgres has no list of its shared memory")
	}
	for item := range int(binary.LittleEndian.Uint32(control[4:])) {
		handle, users := binary.LittleEndian.Uint32(control[16+40*item:]), binary.LittleEndian.Uint32(control[20+40*item:])
		// An odd handle stands for a part of the memory that all of Postgres shares.
		if users > 0 && handle%2 == 0 {
			objects = append(objects, handle)
		}
	}
	folder, _ := os.Stat(data)
	semaphores := uint32(folder.Sys().(*syscall.Stat_t).Ino) + 1
	left := func() []string {
		var found []string
		if _, err := unix.SysvShmCtl(segment, unix.IPC_STAT, &unix.SysvShmDesc{}); err == nil {
			found = append(found, fmt.Sprint("segment ", segment))
		}
		for _, handle := range objects {
			if sharedObject(handle) != nil {
				found = append(found, fmt.Sprint("object ", handle))
			}
		}
		if runtime.GOOS == "darwin" {
			if _, _, err := syscall.Syscall(255, uintptr(semaphores), 0, 0); err == 0 { // semget
				found = append(found, fmt.Sprint("semaphores ", semaphores))
			}
		}
		return found
	}
	if found := left(); len(found) < map[string]int{"linux": 2, "darwin": 3}[runtime.GOOS] {
		t.Fatalf("found only %v of the memory of a running Postgres", found)
	}
	return left
}

// sharedObject reads one of Postgres's shared memory objects, or returns nil when there is none.
func sharedObject(handle uint32) []byte {
	name := "/PostgreSQL." + strconv.FormatUint(uint64(handle), 10)
	if runtime.GOOS == "linux" {
		content, _ := os.ReadFile("/dev/shm" + name)
		return content
	}
	path, _ := syscall.BytePtrFromString(name)
	file, _, err := syscall.Syscall(266, uintptr(unsafe.Pointer(path)), syscall.O_RDONLY, 0) // shm_open
	if err != 0 {
		return nil
	}
	defer syscall.Close(int(file))
	content, _ := syscall.Mmap(int(file), 0, os.Getpagesize(), syscall.PROT_READ, syscall.MAP_SHARED)
	return content
}

// runQuietly runs a command that does nothing and returns what Gobag said.
func runQuietly(t *testing.T, temporary string, environment ...string) string {
	t.Helper()
	output, err := gobag(temporary, environment, "run", "--", "true").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	expectNoLeftovers(t, temporary)
	return string(output)
}

func TestDamagedTemplateIsReplaced(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", "")
	temporary, own := temporaryFolder(t), "HOME="+os.Getenv("HOME")
	if said := runQuietly(t, temporary, own); !strings.Contains(said, "This happens once") {
		t.Errorf("the first run said %q", said)
	}
	cache, _ := os.UserCacheDir()
	template := entries(filepath.Join(cache, "gobag"), templatePrefix)[0]
	data := filepath.Join(template, templateData)
	for name, damage := range map[string]func() error{
		"a file is gone":          func() error { return os.Remove(filepath.Join(data, "global", "pg_control")) },
		"an empty folder is gone": func() error { return os.Remove(filepath.Join(data, "pg_notify")) },
		"a file is cut off":       func() error { return os.Truncate(filepath.Join(data, "base", "1", "1259"), 8192) },
		"a byte changed":          func() error { return overwrite(filepath.Join(data, "base", "5", "1259"), 5000) },
		"the checksum is gone":    func() error { return os.Remove(filepath.Join(template, checksumName)) },
		"only the folder is left": func() error { return os.RemoveAll(data) },
	} {
		if err := damage(); err != nil {
			t.Fatal(err)
		}
		if said := runQuietly(t, temporary, own); strings.Count(said, "\n") != 1 || !strings.Contains(said, "damaged") {
			t.Errorf("when %s, Gobag said %q", name, said)
		}
		if said := runQuietly(t, temporary, own); said != "" {
			t.Errorf("after %s was repaired, Gobag said %q", name, said)
		}
	}
}

// Some machines come with a cache that was filled beforehand and cannot be written.
func TestReadOnlyTemplateIsUsed(t *testing.T) {
	own, temporary := t.TempDir(), temporaryFolder(t)
	runQuietly(t, temporary, "HOME="+own)
	exec.Command("chmod", "-R", "a-w", own).Run()
	defer exec.Command("chmod", "-R", "u+w", own).Run()
	if said := runQuietly(t, temporary, "HOME="+own); said != "" {
		t.Errorf("with a read-only template, Gobag said %q", said)
	}
}

func overwrite(path string, at int64) error {
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = file.WriteAt([]byte("changed"), at)
	return err
}

// initdb writes the time zone into its result, so each one has its own template. Templates of
// other keys go when newer ones take their place.
func TestTemplateFollowsTheTimeZone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", "")
	cache, _ := os.UserCacheDir()
	cache = filepath.Join(cache, "gobag")
	for index := range keptTemplates + 2 {
		old := filepath.Join(cache, templatePrefix+strconv.Itoa(index))
		os.MkdirAll(old, 0o700)
		os.Chtimes(old, time.Unix(1, 0), time.Unix(1, 0))
	}
	for _, zone := range []string{"Asia/Tokyo", "America/New_York", "Asia/Tokyo"} {
		output, err := helperCommand(temporaryFolder(t), "query", "HOME="+os.Getenv("HOME"), "TZ="+zone, "GOBAG_HELPER_SQL=show timezone").CombinedOutput()
		if err != nil || !strings.Contains(string(output), "[["+zone+"]]") {
			t.Errorf("in %s Postgres answered %s", zone, output)
		}
	}
	if kept := entries(cache, templatePrefix); len(kept) != keptTemplates {
		t.Errorf("%d templates are kept, want %d", len(kept), keptTemplates)
	}
}

func TestWithoutACacheFolder(t *testing.T) {
	locked := t.TempDir()
	os.Chmod(locked, 0o500)
	for _, own := range []string{"", locked} {
		temporary := temporaryFolder(t)
		if said := runQuietly(t, temporary, "HOME="+own); !strings.Contains(said, "This happens once") {
			t.Errorf("with the home folder %q, the first run said %q", own, said)
		}
		if said := runQuietly(t, temporary, "HOME="+own); said != "" {
			t.Errorf("with the home folder %q, the second run said %q", own, said)
		}
		// Another user can create a folder with this name first. Then no template is taken from it.
		os.Chmod(cacheFolders(temporary)[len(cacheFolders(temporary))-1], 0o755)
		if said := runQuietly(t, temporary, "HOME="+own); !strings.Contains(said, "could not keep") {
			t.Errorf("with a cache folder that is not private, Gobag said %q", said)
		}
	}
}

func TestManyFirstRunsAtOnce(t *testing.T) {
	own, results := "HOME="+t.TempDir(), make(chan string, 6)
	for range cap(results) {
		temporary := temporaryFolder(t)
		go func() {
			output, err := gobag(temporary, []string{own}, "run", "--", "true").CombinedOutput()
			if err != nil {
				t.Errorf("%v\n%s", err, output)
			}
			results <- string(output)
		}()
	}
	said := ""
	for range cap(results) {
		said += <-results
	}
	if strings.Count(said, "\n") != 1 || !strings.Contains(said, "This happens once") {
		t.Errorf("want one run to set up Postgres and the others to use it, but they said:\n%s", said)
	}
}

// The copy skips the empty parts of files. A wrong skip would hand Postgres a damaged database.
func TestCopyFolderKeepsEveryByte(t *testing.T) {
	source, target := filepath.Join(t.TempDir(), "source"), filepath.Join(t.TempDir(), "target")
	block := len(emptyBlock)
	text := bytes.Repeat([]byte("gobag"), block)
	files := map[string][]byte{
		"empty":             {},
		"small":             []byte("PG_VERSION"),
		"inner/zeros":       make([]byte, 3*block+17),
		"inner/gap":         append(append(text[:block+5:block+5], make([]byte, 2*block)...), text...),
		"inner/deep/ending": append(text[:2*block:2*block], make([]byte, block+1)...),
	}
	for name, content := range files {
		os.MkdirAll(filepath.Dir(filepath.Join(source, name)), 0o700)
		os.WriteFile(filepath.Join(source, name), content, 0o600)
	}
	os.MkdirAll(filepath.Join(source, "no-files"), 0o700)
	if _, err := copyFolder(source, target); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if copied, err := os.ReadFile(filepath.Join(target, name)); err != nil || !bytes.Equal(copied, content) {
			t.Errorf("%s differs after the copy: %v, %d bytes, want %d", name, err, len(copied), len(content))
		}
	}
	for _, folder := range []string{"", "inner/deep", "no-files"} {
		if info, err := os.Stat(filepath.Join(target, folder)); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("folder %q is missing or not private: %v", folder, err)
		}
	}
}

func TestPostgresKeepsWhatTestsUse(t *testing.T) {
	if output, err := helperCommand(temporaryFolder(t), "postgres").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
}

func TestExampleProject(t *testing.T) {
	folder, _ := filepath.Abs(filepath.Join("examples", "node"))
	if _, err := os.Stat(filepath.Join(folder, "node_modules")); err != nil {
		t.Fatal("Install the example's packages first with npm ci in examples/node.")
	}
	command := gobag(temporaryFolder(t), nil, "run", "--", "npm", "test")
	command.Dir = folder
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
}

func TestS3RefusesWhatTheStandInLacks(t *testing.T) {
	if output, err := helperCommand(temporaryFolder(t), "s3").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
}

func TestStandInsPrintNothing(t *testing.T) {
	runQuietly(t, temporaryFolder(t)) // creates the template, which Gobag tells the person about
	if output, err := helperCommand(temporaryFolder(t), "hang-ups").CombinedOutput(); err != nil || len(output) > 0 {
		t.Fatalf("%v, and the terminal shows:\n%s", err, output)
	}
}

func TestServicesListenOnIPv6(t *testing.T) {
	if listener, err := net.Listen("tcp", "[::1]:0"); err != nil {
		t.Skip("this machine has no ::1")
	} else {
		listener.Close()
	}
	if output, err := helperCommand(temporaryFolder(t), "ipv6").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}

	// up leaves a usual port alone that another program has only there.
	listener, err := net.Listen("tcp", "[::1]:9092")
	if err != nil || answers(9092) {
		t.Skip("another program has port 9092")
	}
	defer listener.Close()
	command := gobag(temporaryFolder(t), nil, "up")
	stdout, _ := command.StdoutPipe()
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	stopAtEnd(t, command)
	lines := bufio.NewScanner(stdout)
	for lines.Scan() && !strings.Contains(lines.Text(), "KAFKA_BROKERS=") {
	}
	if !addressPattern.MatchString(lines.Text()) || strings.HasSuffix(lines.Text(), ":9092") {
		t.Errorf("another program has port 9092 on ::1, and up printed %q", lines.Text())
	}
}

// Another program can take a port between Gobag finding it free and the server opening it. In this
// bundle one server waits at its first start until the test has taken its port on one address.
func TestServerThatLosesItsPortGetsAnother(t *testing.T) {
	bundle := t.TempDir()
	os.MkdirAll(filepath.Join(bundle, "postgres", "bin"), 0o700)
	content, _ := os.ReadFile(bundled)
	os.WriteFile(filepath.Join(bundle, "gobag"), content, 0o700)
	for _, program := range []string{"postgres/bin/postgres", "postgres/bin/initdb", "valkey-server"} {
		os.WriteFile(filepath.Join(bundle, program), []byte(`#!/bin/sh
for one; do case $last in -p | --port) port=$one ;; esac; last=$one; done
if [ "${0##*/}" = "$LOSER" ] && [ ! -e "$MARKS/port" ]; then
  echo "$port" > "$MARKS/new" && mv "$MARKS/new" "$MARKS/port"
  until [ -e "$MARKS/taken" ]; do sleep 0.01; done
fi
exec "`+filepath.Join(filepath.Dir(bundled), program)+`" "$@"
`), 0o700)
	}
	for _, loopback := range loopbacks() {
		for _, loser := range []string{"postgres", "valkey-server"} {
			marks, mode := t.TempDir(), map[string]string{"127.0.0.1": "check", "::1": "ipv6"}[loopback]
			command := helperCommand(temporaryFolder(t), mode, "AWS_REGION=eu-west-1", "LOSER="+loser, "MARKS="+marks)
			command.Path = filepath.Join(bundle, "gobag")
			output := &bytes.Buffer{}
			command.Stdout, command.Stderr = output, output
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			stopAtEnd(t, command)
			within(time.Minute, func() bool { return len(entries(marks, "port")) == 1 })
			port, _ := os.ReadFile(filepath.Join(marks, "port"))
			listener, err := net.Listen("tcp", net.JoinHostPort(loopback, strings.TrimSpace(string(port))))
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(marks, "taken"), nil, 0o600)
			if err := command.Wait(); err != nil {
				t.Errorf("%s lost its port on %s: %v\n%s", loser, loopback, err, output)
			}
			listener.Close()
		}
	}
}

// startWaiting starts gobag run with a command that waits, and returns once the command runs,
// with the run's Postgres and Valkey.
// The command ends with exit code 7 when the mark is deleted. Its errors are in the file beside it.
func startWaiting(t *testing.T, temporary string) (command *exec.Cmd, servers []process, mark string) {
	mark = filepath.Join(t.TempDir(), "mark")
	command = helperCommand(temporary, "wait", "GOBAG_HELPER_MARK="+mark)
	errors, _ := os.Create(mark + ".errors")
	defer errors.Close()
	command.Stderr = errors
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	stopAtEnd(t, command)
	if !within(time.Minute, func() bool { _, err := os.Stat(mark); return err == nil }) {
		t.Fatal("the command did not start within a minute")
	}
	folders := entries(temporary, runFolderPrefix)
	if len(folders) != 1 {
		t.Fatalf("found %d run folders, want 1", len(folders))
	}
	servers = serversOf(folders[0])
	slices.SortFunc(servers, func(one, other process) int { return strings.Compare(one.name, other.name) })
	if len(servers) != 2 {
		t.Fatalf("found the servers %v, want Postgres and Valkey", servers)
	}
	return command, servers, mark
}

// expectNoLeftovers allows the few seconds that the clean-up after a hard kill takes.
func expectNoLeftovers(t *testing.T, temporary string) {
	t.Helper()
	left := func() []string {
		found := append(entries(temporary, runFolderPrefix), entries(temporary, newFolderPrefix)...)
		for _, one := range naming(temporary) {
			found = append(found, fmt.Sprint(one.pid, " ", arguments(one.pid)))
		}
		return found
	}
	if !within(5*time.Second, func() bool { return len(left()) == 0 }) {
		t.Errorf("still there: %v", left())
	}
}

func answers(port int) bool {
	connection, err := net.DialTimeout("tcp", address(port), 200*time.Millisecond)
	if err == nil {
		connection.Close()
	}
	return err == nil
}

func checkServices(ports []int) error {
	if err := demoPostgres(ports[0]); err != nil {
		return fmt.Errorf("Postgres: %w", err)
	}
	if err := demoValkey(ports[1]); err != nil {
		return fmt.Errorf("Valkey: %w", err)
	}
	if err := demoS3(ports[2]); err != nil {
		return fmt.Errorf("S3: %w", err)
	}
	if err := demoKafka(ports[3]); err != nil {
		return fmt.Errorf("Kafka: %w", err)
	}
	return nil
}

// helper runs inside gobag run, as the command.
func helper(mode string) int {
	switch mode {
	case "signals":
		return recordSignals(os.Getenv("GOBAG_HELPER_MARK"))
	case "terminal":
		return useTerminal()
	case "stubborn":
		signal.Ignore(syscall.SIGTERM)
		os.WriteFile(os.Getenv("GOBAG_HELPER_MARK"), nil, 0o600)
		time.Sleep(time.Minute)
	}
	formats := map[string]string{
		"DATABASE_URL":        `^postgres://postgres@127\.0\.0\.1:(\d+)/postgres\?sslmode=disable$`,
		"REDIS_URL":           `^redis://127\.0\.0\.1:(\d+)$`,
		"AWS_ENDPOINT_URL_S3": `^http://127\.0\.0\.1:(\d+)$`,
		"KAFKA_BROKERS":       `^127\.0\.0\.1:(\d+)$`,
	}
	var ports []int
	for _, name := range []string{"DATABASE_URL", "REDIS_URL", "AWS_ENDPOINT_URL_S3", "KAFKA_BROKERS"} {
		match := regexp.MustCompile(formats[name]).FindStringSubmatch(os.Getenv(name))
		if match == nil {
			fmt.Printf("%s is %q\n", name, os.Getenv(name))
			return 1
		}
		port, _ := strconv.Atoi(match[1])
		ports = append(ports, port)
	}
	switch mode {
	case "check":
		if os.Getenv("AWS_ACCESS_KEY_ID") == "" || os.Getenv("AWS_SECRET_ACCESS_KEY") == "" || os.Getenv("AWS_REGION") != "eu-west-1" {
			fmt.Println("the AWS settings are wrong")
			return 1
		}
		if err := checkServices(ports); err != nil {
			fmt.Println(err)
			return 1
		}
		code, _ := strconv.Atoi(os.Getenv("GOBAG_HELPER_EXIT"))
		return code
	case "wait":
		os.WriteFile(os.Getenv("GOBAG_HELPER_MARK"), nil, 0o600)
		within(time.Minute, func() bool { _, err := os.Stat(os.Getenv("GOBAG_HELPER_MARK")); return err != nil })
		return 7
	case "query":
		rows, err := postgres(ports[0], os.Getenv("GOBAG_HELPER_SQL"))
		fmt.Println(rows, err)
		return 0
	case "together":
		if err := checkServices(ports); err != nil {
			fmt.Println(err)
			return 1
		}
		marks := os.Getenv("GOBAG_HELPER_MARK")
		os.WriteFile(filepath.Join(marks, strconv.Itoa(os.Getpid())), nil, 0o600)
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if entries, _ := os.ReadDir(marks); len(entries) == 2 {
				return 0
			}
		}
		fmt.Println("the other run did not start within a minute")
	case "postgres":
		return postgresChecks(ports[0])
	case "s3":
		return s3Checks("http://" + address(ports[2]))
	case "hang-ups":
		return hangUp(ports[2], ports[3])
	case "ipv6":
		for index := range ports {
			ports[index] = overIPv6(ports[index])
		}
		if err := checkServices(ports); err != nil {
			fmt.Println(err)
			return 1
		}
		return 0
	}
	return 1
}

// recordSignals notes every signal it gets, and starts one more process that does the same in a
// session of its own, as browsers under test often run.
func recordSignals(marks string) int {
	received := make(chan os.Signal, 8)
	signal.Notify(received, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	if os.Getenv("GOBAG_HELPER_CHILD") == "" {
		self, _ := os.Executable()
		child := exec.Command(self, "-test.run=^$")
		child.Env, child.SysProcAttr = append(os.Environ(), "GOBAG_HELPER_CHILD=1"), &syscall.SysProcAttr{Setsid: true}
		child.Start()
	}
	pid := strconv.Itoa(os.Getpid())
	os.WriteFile(filepath.Join(marks, "ready-"+pid), nil, 0o600)
	got, end := "", time.After(time.Minute)
	for {
		select {
		case one := <-received:
			got += one.String() + " "
			os.WriteFile(filepath.Join(marks, "got-"+pid), []byte(got), 0o600)
			// Long enough to see a second one.
			end = time.After(300 * time.Millisecond)
		case <-end:
			return 0
		}
	}
}

// useTerminal repeats the lines it reads, and ends a moment after a Ctrl-C with their number.
func useTerminal() int {
	interrupts, count := make(chan os.Signal, 8), 0
	signal.Notify(interrupts, syscall.SIGINT)
	go func() {
		for lines := bufio.NewScanner(os.Stdin); lines.Scan(); {
			fmt.Println("heard", lines.Text())
		}
	}()
	fmt.Println("listening")
	end := time.After(time.Minute)
	for {
		select {
		case <-interrupts:
			count++
			end = time.After(300 * time.Millisecond)
		case <-end:
			fmt.Println("interrupts:", count)
			return 3
		}
	}
}

// postgresChecks proves that the trimmed Postgres keeps what test suites use.
func postgresChecks(port int) int {
	checks := []struct{ name, sql, want string }{
		{"version", "select version()", "PostgreSQL 18."},
		{"plpgsql", "create function twice(n int) returns int language plpgsql as $$ begin return n * 2; end $$; select twice(21)", "42"},
		{"json", `select '{"tags": ["a", "b"]}'::jsonb -> 'tags' ->> 1`, "b"},
		{"full-text search", "select to_tsvector('english', 'The foxes jumped') @@ to_tsquery('english', 'fox & jump')", "t"},
		{"time zone", "select (timestamptz '2026-07-01 12:00:00+00' at time zone 'America/New_York')::text", "2026-07-01 08:00:00"},
		{"time zone abbreviation", "select (timestamptz '2026-01-01 12:00 PST' at time zone 'UTC')::text", "2026-01-01 20:00:00"},
		{"uuid", "select length(gen_random_uuid()::text)", "36"},
		{"rows", "create table people (id serial primary key, email text); " +
			"insert into people (email) select 'person' || i || '@example.com' from generate_series(1, 500) i; " +
			"create index on people (email); analyze people; select count(*) from people", "500"},
		{"index", "set enable_seqscan = off; explain select id from people where email = 'person250@example.com'", "Index"},
		{"collation", "select string_agg(word, ' ' order by word) from (values ('b'), ('B'), ('a'), ('A')) as words(word)", "a A b B"},
		{"punctuation", "select string_agg(word, ' ' order by word) from (values ('queue_aaa'), ('queue2'), ('queue-b')) as words(word)", "queue2 queue_aaa queue-b"},
		{"symbols", "select string_agg(word, ' ' order by word) from (values ('a+32@ab.org'), ('a.106@high.com'), ('job+60@my.dev'), ('job59@order.com')) as words(word)",
			"a.106@high.com a+32@ab.org job59@order.com job+60@my.dev"},
		{"databases", "select count(distinct datlocale) || ' ' || min(datlocale) from pg_database where datname in ('postgres', 'template0', 'template1', 'made')",
			"1 @colAlternate=shifted;kv=symbol"},
		{"case", "select lower('ÉCOLE')", "école"},
		{"xml", "select xpath('/a/text()', '<a>gobag</a>'::xml)::text", "{gobag}"},
		{"client encoding", "set client_encoding = 'LATIN1'; select 'é'", "\xe9"},
	}
	failed := 0
	if _, err := postgres(port, "create database made"); err != nil {
		fmt.Printf("create database: %v\n", err)
		failed++
	}
	for _, check := range checks {
		rows, err := postgres(port, check.sql)
		if err == nil && (len(rows) == 0 || !strings.Contains(rows[0][0], check.want)) {
			err = fmt.Errorf("got %q, want %q", rows, check.want)
		}
		if err != nil {
			fmt.Printf("%s: %v\n", check.name, err)
			failed++
		}
	}

	// A connection that makes ICU read a language tag takes several times as long as one that does
	// not. The fastest of many tells the two apart on a busy computer too.
	postgres(port, "create collation tag (provider = icu, locale = 'und-u-ka-shifted-kv-symbol')")
	fastest := [2]time.Duration{time.Minute, time.Minute}
	for range 30 {
		for index, sql := range []string{"select 'a' < 'b'", "select 'a' < 'b' collate tag"} {
			began := time.Now()
			if _, err := postgres(port, sql); err != nil {
				fmt.Printf("%s: %v\n", sql, err)
				failed++
			}
			fastest[index] = min(fastest[index], time.Since(began))
		}
	}
	if fastest[0]*2 > fastest[1] {
		fmt.Printf("a new connection takes %v, and %v with a language tag\n", fastest[0], fastest[1])
		failed++
	}

	// Every client encoding loads its conversion library, and every extension left in the
	// trimmed build can be created.
	encodings, err := postgres(port, "select pg_encoding_to_char(contoencoding) from pg_conversion where conforencoding = pg_char_to_encoding('UTF8')")
	if err != nil || len(encodings) < 30 {
		fmt.Printf("encodings: %v, %d found\n", err, len(encodings))
		failed++
	}
	for _, encoding := range encodings {
		if _, err := postgres(port, "set client_encoding = '"+encoding[0]+"'; select 'a'"); err != nil {
			fmt.Printf("client encoding %s: %v\n", encoding[0], err)
			failed++
		}
	}
	extensions, err := postgres(port, "select name from pg_available_extensions where installed_version is null order by name")
	if err != nil || len(extensions) < 40 {
		fmt.Printf("extensions: %v, %d found\n", err, len(extensions))
		failed++
	}
	for _, extension := range extensions {
		if _, err := postgres(port, `create extension if not exists "`+extension[0]+`" cascade`); err != nil {
			fmt.Printf("extension %s: %v\n", extension[0], err)
			failed++
		}
	}
	if rows, err := postgres(port, "select encode(digest('gobag', 'sha256'), 'hex')"); err != nil || len(rows[0][0]) != 64 {
		fmt.Printf("pgcrypto: %v %q\n", err, rows)
		failed++
	}
	return min(failed, 1)
}

// overIPv6 returns a port on 127.0.0.1 that leads to a port on ::1, for the clients that use only the first.
func overIPv6(port int) int {
	listener, _ := net.Listen("tcp", address(0))
	go func() {
		for {
			client, _ := listener.Accept()
			service, err := net.Dial("tcp", net.JoinHostPort("::1", strconv.Itoa(port)))
			if err != nil {
				client.Close()
				continue
			}
			go func() { io.Copy(service, client); service.Close() }()
			go func() { io.Copy(client, service); client.Close() }()
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

// hangUp leaves during answers, which makes gofakes3 answer twice, and sends Kafka what it cannot read.
func hangUp(s3, kafka int) int {
	large := "http://" + address(s3) + "/demo/large"
	request, _ := http.NewRequest(http.MethodPut, large, strings.NewReader(strings.Repeat("gobag", 2<<20)))
	response, err := http.DefaultClient.Do(request)
	for range 10 {
		if err != nil {
			fmt.Println(err)
			return 1
		}
		response.Body.Close()
		response, err = http.Get(large)
	}
	if connection, err := net.Dial("tcp", address(kafka)); err == nil {
		io.WriteString(connection, "this is not a Kafka request")
		connection.Close()
	}
	// The stand-ins notice a moment later.
	time.Sleep(200 * time.Millisecond)
	return 0
}

// s3Checks proves that a request for what the stand-in lacks changes nothing, and that the
// parameters that AWS clients add to other requests do no harm.
func s3Checks(endpoint string) int {
	failed, answer := 0, ""
	expect := func(code int, text, method, path, body string, header ...string) {
		request, _ := http.NewRequest(method, endpoint+path, strings.NewReader(body))
		if len(header) == 2 {
			request.Header.Set(header[0], header[1])
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			panic(err)
		}
		defer response.Body.Close()
		content, _ := io.ReadAll(response.Body)
		answer = string(content)
		if response.StatusCode != code || method != "HEAD" && !strings.Contains(answer, text) {
			fmt.Printf("%s %s %q answered %d %s, want %d %s\n", method, path, header, response.StatusCode, answer, code, text)
			failed = 1
		}
	}
	refused := func(method, path string, header ...string) {
		expect(501, "<Code>NotImplemented</Code>", method, path, "<Configuration/>", header...)
	}
	expect(200, "", "PUT", "/empty", "")
	expect(200, "", "PUT", "/full/file", "original")
	for name, answered := range subresources {
		for _, method := range []string{"GET", "HEAD", "PUT", "POST", "DELETE"} {
			if method != answered {
				refused(method, "/empty?"+name)
				refused(method, "/full/file?versionId=null&"+name+"=")
			}
		}
	}
	refused("DELETE", "/full/file?uploadId=")
	refused("PUT", "/full/file?partNumber=1&uploadId=1", "X-Amz-Copy-Source", "/full/file")
	refused("PUT", "/full/file", "X-Amz-Write-Offset-Bytes", "8")
	refused("PUT", "/full/file", "If-None-Match", `"0123456789abcdef-2"`)
	refused("DELETE", "/full/file", "If-Match", `"0123456789abcdef"`)
	form := []string{"Content-Type", "multipart/form-data; boundary=end"}
	fields := "--end\r\nContent-Disposition: form-data; name=\"key\"\r\n\r\n%s\r\n--end\r\n" +
		"Content-Disposition: form-data; name=\"file\"; filename=\"a\"\r\n\r\nform\r\n--end--\r\n"
	expect(501, "NotImplemented", "POST", "/full", fmt.Sprintf(fields, "${filename}"), form...)
	expect(200, "<Name>empty</Name>", "GET", "/", "")
	expect(200, "<KeyCount>1</KeyCount>", "GET", "/full?list-type=2&prefix=fi&max-keys=9&x-id=ListObjectsV2", "")

	expect(200, "original", "GET", "/full/file?X-Amz-Signature=0&response-content-type=text/csv&partNumber=1&x-id=GetObject", "")
	expect(200, "", "PUT", "/full/file?acl", "")
	expect(200, "LocationConstraint", "GET", "/full?location", "")
	expect(200, "", "PUT", "/full?versioning", "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>")
	expect(200, "<UploadId>", "POST", "/full/file?uploads", "")
	upload := "/full/file?uploadId=" + regexp.MustCompile("<UploadId>(.*)</UploadId>").FindStringSubmatch(answer)[1]
	expect(200, "", "PUT", upload+"&partNumber=1&x-id=UploadPart", "in parts")
	expect(200, "<ETag>", "POST", upload, fmt.Sprintf("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>%x</ETag></Part>"+
		"</CompleteMultipartUpload>", md5.Sum([]byte("in parts"))))
	expect(200, "in parts", "GET", "/full/file", "")
	expect(200, "original", "GET", "/full/file?versionId=null", "")
	expect(200, "", "POST", "/full", fmt.Sprintf(fields, "form"), form...)
	expect(200, "<Key>form</Key>", "POST", "/full?delete", "<Delete><Object><Key>form</Key></Object></Delete>")
	expect(204, "", "DELETE", "/empty", "")
	return failed
}
