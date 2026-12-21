package main

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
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
		runs, _ := filepath.Glob(filepath.Join(folder, runFolderPrefix+"*"))
		for _, run := range runs {
			for _, name := range []string{"Postgres", "Valkey"} {
				if pid := readPid(pidPath(run, name)); pid > 0 && strings.Contains(commandLine(pid), run+string(filepath.Separator)) {
					syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
	})
	return folder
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
	expectNoLeftovers(t, temporary, nil)
}

func TestRunPassesAddressesAndExitCode(t *testing.T) {
	for _, code := range []int{0, 7} {
		temporary := temporaryFolder(t)
		command := helperCommand(temporary, "check", "GOBAG_HELPER_EXIT="+strconv.Itoa(code), "AWS_REGION=eu-west-1")
		output, _ := command.CombinedOutput()
		if command.ProcessState.ExitCode() != code {
			t.Fatalf("exit code %d, want %d:\n%s", command.ProcessState.ExitCode(), code, output)
		}
		expectNoLeftovers(t, temporary, nil)
	}
}

func TestRunStopsEverythingAfterSignals(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		temporary := temporaryFolder(t)
		command, pids := startWaiting(t, temporary)
		command.Process.Signal(signal)
		command.Wait()
		if code := command.ProcessState.ExitCode(); code != 128+int(signal) {
			t.Errorf("after %v the exit code is %d, want %d", signal, code, 128+int(signal))
		}
		expectNoLeftovers(t, temporary, pids)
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

func TestNextStartCleansUpAfterHardKill(t *testing.T) {
	temporary := temporaryFolder(t)
	command, pids := startWaiting(t, temporary)
	command.Process.Kill()
	command.Wait()
	folders, _ := filepath.Glob(filepath.Join(temporary, runFolderPrefix+"*"))
	if len(folders) != 1 || !strings.Contains(commandLine(pids[0]), folders[0]) {
		t.Fatalf("after a hard kill, want the run folder and its Postgres left over; found %v", folders)
	}

	// A leftover folder that records the id of a process which is not that run's server: the
	// system gave the id to another program after the server ended.
	foreign := exec.Command("sleep", "60")
	if err := foreign.Start(); err != nil {
		t.Fatal(err)
	}
	foreignEnded := make(chan struct{})
	go func() { foreign.Wait(); close(foreignEnded) }()
	defer foreign.Process.Kill()
	stale := filepath.Join(temporary, runFolderPrefix+"stale")
	os.Mkdir(stale, 0o700)
	os.WriteFile(filepath.Join(stale, lockName), nil, 0o600)
	for _, name := range []string{"Postgres", "Valkey"} {
		os.WriteFile(pidPath(stale, name), []byte(strconv.Itoa(foreign.Process.Pid)), 0o600)
	}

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
	os.Remove(file)
	os.RemoveAll(shared)
	expectNoLeftovers(t, temporary, pids)
	select {
	case <-foreignEnded:
		t.Error("the next run stopped a process that was not a Gobag server")
	default:
	}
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
		expectNoLeftovers(t, temporary, nil)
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
	if err := copyFolder(source, target, ""); err != nil {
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

// startWaiting starts gobag run with a command that waits, and returns once the command runs,
// with the process ids of Postgres and Valkey.
func startWaiting(t *testing.T, temporary string) (*exec.Cmd, []int) {
	mark := filepath.Join(t.TempDir(), "mark")
	command := helperCommand(temporary, "wait", "GOBAG_HELPER_MARK="+mark)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	stopAtEnd(t, command)
	for deadline := time.Now().Add(time.Minute); readPid(mark) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the command did not start within a minute")
		}
	}
	folders, _ := filepath.Glob(filepath.Join(temporary, runFolderPrefix+"*"))
	if len(folders) != 1 {
		t.Fatalf("found %d run folders, want 1", len(folders))
	}
	// After a hard kill of Gobag, nothing else stops the waiting command.
	waiting := readPid(mark)
	t.Cleanup(func() {
		if strings.Contains(commandLine(waiting), "-test.run=^$") {
			syscall.Kill(waiting, syscall.SIGKILL)
		}
	})
	return command, []int{readPid(pidPath(folders[0], "Postgres")), readPid(pidPath(folders[0], "Valkey"))}
}

func expectNoLeftovers(t *testing.T, temporary string, pids []int) {
	t.Helper()
	for _, pattern := range []string{runFolderPrefix + "*", newFolderPattern} {
		if folders, _ := filepath.Glob(filepath.Join(temporary, pattern)); len(folders) > 0 {
			t.Errorf("folders left: %v", folders)
		}
	}
	for _, pid := range pids {
		if pid == 0 {
			t.Error("a server's process id was not recorded")
		} else if line := commandLine(pid); strings.Contains(line, temporary) {
			t.Errorf("process %d is still running: %s", pid, line)
		}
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
		os.WriteFile(os.Getenv("GOBAG_HELPER_MARK"), []byte(strconv.Itoa(os.Getpid())), 0o600)
		time.Sleep(5 * time.Minute)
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
	}
	return 1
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
		{"case", "select lower('ÉCOLE')", "école"},
		{"xml", "select xpath('/a/text()', '<a>gobag</a>'::xml)::text", "{gobag}"},
		{"client encoding", "set client_encoding = 'LATIN1'; select 'é'", "\xe9"},
	}
	failed := 0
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
