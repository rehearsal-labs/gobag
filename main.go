// Gobag starts Postgres, Valkey and stand-ins for S3 and Kafka, so a project's tests run without Docker.
package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/sys/unix"
)

const version = "0.1.0"

const help = `Gobag runs tests with Postgres, Valkey and stand-ins for S3 and Kafka without Docker.

Usage:
  gobag run -- <command>   Start the services, run the command, then stop the services.
  gobag up                 Start the services on their usual ports where those are free. Ctrl-C stops them.
  gobag demo               Start the services, write and read on each, then stop them.
  gobag --version          Print the version.

Postgres and Valkey are the real engines. Valkey is the open fork of Redis.
S3 and Kafka are stand-ins that run inside Gobag: gofakes3 and kfake.

The command gets DATABASE_URL, REDIS_URL, AWS_ENDPOINT_URL_S3 and KAFKA_BROKERS.
`

var labels = [4]struct{ name, kind string }{
	{"Postgres", "real engine"},
	{"Valkey", "real engine"},
	{"S3", "stand-in (gofakes3)"},
	{"Kafka", "stand-in (kfake)"},
}

func main() {
	arguments := os.Args[1:]
	switch {
	case len(arguments) == 1 && arguments[0] == "--version":
		fmt.Println("gobag " + version)
	case len(arguments) == 1 && arguments[0] == "--help":
		fmt.Print(help)
	case len(arguments) > 2 && arguments[0] == "run" && arguments[1] == "--":
		os.Exit(run(arguments[2:]))
	case len(arguments) == 1 && arguments[0] == "up":
		os.Exit(up())
	case len(arguments) == 1 && arguments[0] == "demo":
		os.Exit(demo())
	default:
		fmt.Fprint(os.Stderr, help)
		os.Exit(2)
	}
}

// Gobag keeps running after these signals, so it can stop the services and delete the folder.
func catchSignals() chan os.Signal {
	// Without this, a closed output pipe, as in gobag demo | head -1, kills Gobag at its next
	// line and the services stay up. With it, the line is lost and Gobag carries on to the stop.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	return signals
}

// begin starts the services. When it cannot, or a stop signal arrived meanwhile, it returns the exit code.
func begin(signals chan os.Signal, usual bool) (*services, int) {
	started, err := start(usual)
	if code, stopped := signalled(signals); stopped {
		if err == nil {
			started.stop()
		}
		return nil, code
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return nil, 1
	}
	return started, 0
}

func run(command []string) int {
	signals := catchSignals()
	started, code := begin(signals, false)
	if started == nil {
		return code
	}
	defer started.stop()

	environment := append(os.Environ(), started.environment()...)
	// AWS clients refuse to start without credentials and a region. The S3 stand-in checks neither.
	for _, setting := range []string{"AWS_ACCESS_KEY_ID=gobag", "AWS_SECRET_ACCESS_KEY=gobag", "AWS_REGION=us-east-1"} {
		name, _, _ := strings.Cut(setting, "=")
		if _, set := os.LookupEnv(name); !set {
			environment = append(environment, setting)
		}
	}
	child := exec.Command(command[0], command[1:]...)
	child.Env, child.Stdin, child.Stdout, child.Stderr = environment, os.Stdin, os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "Gobag could not start %s: %v\nCheck the command's name and that it can run.\n", command[0], err)
		// The shell's own codes: 126 for a command that may not run, 127 for one that is not found.
		if errors.Is(err, fs.ErrPermission) {
			return 126
		}
		return 127
	}
	exited := make(chan struct{})
	go func() { child.Wait(); close(exited) }()
	for {
		select {
		case received := <-signals:
			if received != syscall.SIGINT || !interruptedFromTerminal() {
				child.Process.Signal(received)
			}
		case <-exited:
			if status := child.ProcessState.Sys().(syscall.WaitStatus); status.Signaled() {
				return 128 + int(status.Signal())
			}
			return child.ProcessState.ExitCode()
		}
	}
}

func up() int {
	signals := catchSignals()
	started, code := begin(signals, true)
	if started == nil {
		return code
	}
	defer started.stop()
	table := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	for index, variable := range started.environment() {
		fmt.Fprintf(table, "%s\t%s\t%s\n", labels[index].name, labels[index].kind, variable)
	}
	table.Flush()
	fmt.Println("\nPress Ctrl-C to stop.")
	// Ctrl-C is how up is meant to end. Any other signal is reported as one.
	if received := <-signals; received != syscall.SIGINT {
		return 128 + int(received.(syscall.Signal))
	}
	return 0
}

func demo() int {
	signals := catchSignals()
	began := time.Now()
	started, code := begin(signals, false)
	if started == nil {
		return code
	}
	fmt.Printf("Gobag %s started the four services in %d ms.\n\n", version, time.Since(began).Milliseconds())
	checks := [4]struct {
		did string
		run func() error
	}{
		{"wrote and read a row", func() error { return demoPostgres(started.postgres.port) }},
		{"wrote and read a key", func() error { return demoValkey(started.valkey.port) }},
		{"wrote and read an object", func() error { return demoS3(started.s3Port) }},
		{"sent and received a message", func() error { return demoKafka(started.kafkaPort) }},
	}
	failed := false
	table := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	for index, check := range checks {
		checkBegan := time.Now()
		result := check.did
		if err := check.run(); err != nil {
			result, failed = "failed: "+err.Error(), true
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%.1f ms\n", labels[index].name, labels[index].kind, result, time.Since(checkBegan).Seconds()*1000)
	}
	table.Flush()
	if err := started.stop(); err != nil {
		fmt.Fprintf(os.Stderr, "\nGobag stopped the services but could not delete %s: %v\nDelete that folder by hand.\n", started.folder, err)
		failed = true
	} else {
		fmt.Println("\nGobag stopped the services and deleted their temporary folder.")
	}
	if code, stopped := signalled(signals); stopped {
		return code
	}
	if failed {
		return 1
	}
	return 0
}

// signalled reports, without waiting, a stop signal that has arrived already.
func signalled(signals chan os.Signal) (int, bool) {
	select {
	case received := <-signals:
		return 128 + int(received.(syscall.Signal)), true
	default:
		return 0, false
	}
}

// interruptedFromTerminal reports whether a Ctrl-C came from the terminal. The terminal sends it
// to the whole foreground process group, so the command has it already.
func interruptedFromTerminal() bool {
	terminal, err := os.Open("/dev/tty")
	if err != nil {
		return false
	}
	defer terminal.Close()
	group, err := unix.IoctlGetInt(int(terminal.Fd()), unix.TIOCGPGRP)
	return err == nil && group == unix.Getpgrp()
}
