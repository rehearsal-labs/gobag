package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// silent takes what Go's HTTP server reports, such as each client that hangs up during an answer.
// It would appear in the output of the person's tests.
var silent = log.New(io.Discard, "", 0)

// loopbacks holds the addresses that the services listen on. Most machines look up localhost as
// ::1 first, and a few containers have no ::1.
var loopbacks = sync.OnceValue(func() []string {
	listener, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		return []string{"127.0.0.1"}
	}
	listener.Close()
	return []string{"127.0.0.1", "::1"}
})

// listenOn opens one port on every loopback address, or none. With port 0, the system chooses the
// port for the first address. Whether a program answers is checked first, because macOS lets two
// programs listen on one port at different addresses.
func listenOn(port int) (net.Listener, error) {
	all := &listeners{accepted: make(chan accepted), closed: make(chan struct{})}
	for _, loopback := range loopbacks() {
		if port > 0 {
			if connection, err := net.DialTimeout("tcp", net.JoinHostPort(loopback, strconv.Itoa(port)), 200*time.Millisecond); err == nil {
				connection.Close()
				all.Close()
				return nil, fmt.Errorf("port %d on %s: %w", port, loopback, syscall.EADDRINUSE)
			}
		}
		listener, err := net.Listen("tcp", net.JoinHostPort(loopback, strconv.Itoa(port)))
		if err != nil {
			all.Close()
			return nil, err
		}
		port = listener.Addr().(*net.TCPAddr).Port
		all.each = append(all.each, listener)
		go all.accept(listener)
	}
	return all, nil
}

// listeners is one listener to the servers inside Gobag, which take only one, and accepts from several.
type listeners struct {
	each     []net.Listener
	accepted chan accepted
	closed   chan struct{}
	once     sync.Once
}

type accepted struct {
	connection net.Conn
	err        error
}

func (l *listeners) accept(one net.Listener) {
	for {
		connection, err := one.Accept()
		select {
		case l.accepted <- accepted{connection, err}:
		case <-l.closed:
			if err == nil {
				connection.Close()
			}
			return
		}
	}
}

func (l *listeners) Accept() (net.Conn, error) {
	select {
	case next := <-l.accepted:
		return next.connection, next.err
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *listeners) Close() error {
	l.once.Do(func() {
		close(l.closed)
		for _, one := range l.each {
			one.Close()
		}
	})
	return nil
}

// Addr is the address on 127.0.0.1, which Kafka clients are told to connect to.
func (l *listeners) Addr() net.Addr { return l.each[0].Addr() }

// postgresListens reports whether a started Postgres has its port on every loopback address.
// Postgres also starts when another program took the port on one of them, and that program would
// get connections meant for Postgres. This ends such a Postgres, so launch tries another port.
func postgresListens(s *server) bool {
	content, _ := os.ReadFile(s.log)
	for _, loopback := range loopbacks() {
		if !strings.Contains(string(content), fmt.Sprintf("address %q, port %d\n", loopback, s.port)) {
			s.stop()
			return false
		}
	}
	return true
}
