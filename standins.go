package main

import (
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/johannesboyne/gofakes3"
)

// gofakes3 ignores a query parameter that it does not know. A request to lock an object would
// overwrite the object, and one to delete a bucket's policy would delete the bucket. These are the
// parts of a bucket or an object that S3's API names in the query, as of December 2026, each with
// the only method that gofakes3 answers for it, if there is one. It knows the others itself:
// tagging, uploads, uploadId, versioning and versions.
var subresources = map[string]string{
	// gofakes3 checks no permissions, so it accepts new ones, but it has none to show.
	"acl":      http.MethodPut,
	"delete":   http.MethodPost,
	"location": http.MethodGet,

	"abac": "", "accelerate": "", "analytics": "", "annotation": "", "attributes": "", "cors": "",
	"default-storage-class": "", "encryption": "", "intelligent-tiering": "", "inventory": "",
	"legal-hold": "", "lifecycle": "", "logging": "", "metadataAnnotationTable": "",
	"metadataConfiguration": "", "metadataInventoryTable": "", "metadataJournalTable": "",
	"metadataTable": "", "metrics": "", "notification": "", "object-lock": "",
	"ownershipControls": "", "part": "", "policy": "", "policyStatus": "", "publicAccessBlock": "",
	"renameObject": "", "replication": "", "requestPayment": "", "restore": "", "retention": "",
	"select": "", "session": "", "torrent": "", "website": "",
}

// silent takes what Go's HTTP server reports, such as each client that hangs up during an answer.
// It would appear in the output of the person's tests.
var silent = log.New(io.Discard, "", 0)

// refuseUnsupported answers what gofakes3 would take for another request as S3 answers a request
// for something it does not have.
func refuseUnsupported(standIn http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		lacking := unsupported(request)
		if lacking == "" {
			standIn.ServeHTTP(writer, request)
			return
		}
		// Some clients read the answer only once they have sent everything.
		io.Copy(io.Discard, request.Body)
		writer.Header().Set("Content-Type", "application/xml")
		writer.Header().Set("Access-Control-Allow-Origin", "*")
		writer.WriteHeader(http.StatusNotImplemented)
		io.WriteString(writer, xml.Header)
		xml.NewEncoder(writer).Encode(gofakes3.ErrorResponse{Code: gofakes3.ErrNotImplemented,
			Message: "Gobag refused this request and changed nothing, because its S3 stand-in does not support " + lacking + ". Run this test against S3 itself."})
	})
}

// unsupported names what a request asks for that gofakes3 lacks, or nothing. gofakes3 ignores many
// headers too. The ones here would make it overwrite, delete or misplace an object that S3 keeps.
func unsupported(request *http.Request) string {
	query, headers, method := request.URL.Query(), request.Header, request.Method
	// A browser asks with OPTIONS whether it may send the request itself.
	if method == http.MethodOptions {
		return ""
	}
	for name := range query {
		if answered, found := subresources[name]; found && method != answered {
			return name
		}
	}
	writes := method == http.MethodPut || method == http.MethodPost
	switch {
	case query.Has("uploadId") && query.Get("uploadId") == "":
		return "an empty uploadId"
	case query.Has("uploadId") && headers.Get("X-Amz-Copy-Source") != "":
		return "copying an object into a part of an upload"
	case method == http.MethodPut && headers.Get("X-Amz-Write-Offset-Bytes") != "":
		return "appending to an object"
	case method == http.MethodDelete && headers.Get("If-Match")+headers.Get("X-Amz-If-Match-Last-Modified-Time")+headers.Get("X-Amz-If-Match-Size") != "":
		return "a condition on a delete"
	case writes && strings.Contains(headers.Get("If-None-Match")+headers.Get("X-Amz-Copy-Source-If-None-Match"), "-"):
		// Only the ETag of a multipart upload has a dash, and gofakes3 forgets that ETag.
		return "a condition with the ETag of a multipart upload"
	case method == http.MethodPost && strings.HasPrefix(headers.Get("Content-Type"), "multipart/form-data") &&
		strings.Contains(request.PostFormValue("key"), "${filename}"):
		return "${filename} in the key of a form upload"
	}
	return ""
}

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

// listeners is one listener to the stand-ins, which take only one, and accepts from several.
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
