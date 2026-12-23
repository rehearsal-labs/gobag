// Package s3 is Gobag's own S3 server. It answers as AWS does, keeps everything for one run only,
// and refuses what it does not serve in place of ignoring it.
//
// Each request goes through the same steps: name the operation, check the signature, check access,
// read the body, act. An operation lives in the file of its topic, which registers it with serve.
package s3

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"time"
)

//go:generate go run ./cmd/operations

// Credentials is the key pair whose signatures the server checks. It cannot check those of another
// pair, and accepts them.
type Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
}

// Server answers S3 requests from what it holds for one run.
type Server struct {
	credentials Credentials
	store       *store
	now         func() time.Time // for signatures, so that a test can check the examples AWS published
}

// New returns a server that keeps large bodies as files inside folder, which must exist.
func New(folder string, credentials Credentials) *Server {
	return &Server{credentials: credentials, store: newStore(folder), now: time.Now}
}

// Close stops the server from creating files, so that the folder can be deleted while a request is
// still running. Closing connections is up to the HTTP server.
func (s *Server) Close() { s.store.pieces.close() }

// call is one request on its way through the server.
type call struct {
	server  *Server
	request *http.Request
	answer  http.ResponseWriter
	id      string

	path        string // as it was sent
	bucket, key string
	inHost      bool // The bucket is in the name of the host.
	query       []parameter
	headers     http.Header // also holds the headers that a presigned address carries in its query
	operation   *operation
	signature   signature
	answered    bool
}

func (s *Server) ServeHTTP(answer http.ResponseWriter, request *http.Request) {
	c := &call{server: s, request: request, answer: answer, id: rand.Text()[:16]}
	c.set("Server", "AmazonS3")
	c.set("x-amz-request-id", c.id)
	c.set("x-amz-id-2", rand.Text())
	defer func() {
		if cause := recover(); cause != nil {
			c.fail(fmt.Errorf("%v", cause))
		}
	}()
	if err := c.serve(); err != nil {
		c.fail(err)
	}
}

func (c *call) serve() error {
	if err := c.locate(); err != nil {
		return err
	}
	if c.request.Method == http.MethodOptions {
		return c.preflight()
	}
	if c.request.Header.Get("Origin") != "" {
		_ = c.share() // Only the browser enforces the rules. The request goes on without the headers too.
	}
	act, err := c.name()
	if err != nil {
		return err
	}
	if err := c.authenticate(); err != nil {
		return err
	}
	if err := c.authorize(); err != nil {
		return err
	}
	return act(c)
}

// set adds a header to the answer with its name spelled as AWS does, which Go would change.
func (c *call) set(name, value string) { c.answer.Header()[name] = []string{value} }

// begin sends the status and the headers. After it, an error can only end the connection.
func (c *call) begin(status int) {
	c.answered = true
	c.answer.WriteHeader(status)
}

func (c *call) fail(err error) {
	if c.answered {
		// The client learns from the closed connection that the answer is incomplete.
		panic(http.ErrAbortHandler)
	}
	var known *failure
	if !errors.As(err, &known) {
		known = fail(http.StatusInternalServerError, "InternalError",
			fmt.Sprintf("Gobag's S3 server failed: %v. Report this at https://github.com/rehearsal-labs/gobag/issues.", err))
	}
	// Some clients read the answer only once they have sent everything. One that asked with Expect
	// waits for the answer first, and reading would tell it to go on.
	if c.request.Header.Get("Expect") == "" {
		http.NewResponseController(c.answer).EnableFullDuplex()
		defer drain(c.request.Body)
	}
	c.writeFailure(known)
}
