package s3

import (
	"bufio"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var pair = Credentials{AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}

// client sends requests as an SDK does, signed with a pair.
type client struct {
	t       *testing.T
	server  *Server
	address string
	folder  string
	pair    Credentials
	region  string
}

func newClient(t *testing.T) *client {
	t.Helper()
	folder := t.TempDir()
	server := New(folder, pair)
	listening := httptest.NewServer(server)
	t.Cleanup(listening.Close)
	return &client{t, server, listening.Listener.Addr().String(), folder, pair, defaultRegion}
}

// newBucket returns a client of a server that holds the bucket "bucket".
func newBucket(t *testing.T) *client {
	c := newClient(t)
	c.do("PUT", "/bucket", "").expect(200, "")
	return c
}

type answer struct {
	t       *testing.T
	request string
	status  int
	header  http.Header
	body    string
}

func (c *client) request(method, target, body string, headers ...string) *http.Request {
	c.t.Helper()
	request, err := http.NewRequest(method, "http://"+c.address+target, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	for i := 0; i < len(headers); i += 2 {
		if headers[i] == "Host" {
			request.Host = headers[i+1]
		} else {
			request.Header.Set(headers[i], headers[i+1])
		}
	}
	return request
}

// do sends a signed request. The headers are names and values in turn.
func (c *client) do(method, target, body string, headers ...string) *answer {
	c.t.Helper()
	request := c.request(method, target, body, headers...)
	if request.Header.Get("X-Amz-Content-Sha256") == "" {
		request.Header.Set("X-Amz-Content-Sha256", digest([]byte(body)))
	}
	sign(request, c.pair, c.region, time.Now())
	return c.send(request)
}

func (c *client) send(request *http.Request) *answer {
	c.t.Helper()
	response, err := http.DefaultTransport.RoundTrip(request)
	if err != nil {
		c.t.Fatalf("%s %s: %v", request.Method, request.URL, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		c.t.Fatalf("%s %s: %v", request.Method, request.URL, err)
	}
	return &answer{c.t, request.Method + " " + request.URL.RequestURI(), response.StatusCode, response.Header, string(body)}
}

// expect checks the status and the code of an error.
func (a *answer) expect(status int, code string) *answer {
	a.t.Helper()
	if found := a.element("Code"); a.status != status || a.header.Get("Content-Type") == "application/xml" && a.body != "" && found != code {
		a.t.Fatalf("%s answered %d %s, expected %d %s\n%s", a.request, a.status, found, status, code, a.body)
	}
	return a
}

func (a *answer) expectHeaders(headers ...string) *answer {
	a.t.Helper()
	for i := 0; i < len(headers); i += 2 {
		if found := a.header.Get(headers[i]); found != headers[i+1] {
			a.t.Errorf("%s answered %s: %q, expected %q", a.request, headers[i], found, headers[i+1])
		}
	}
	return a
}

func (a *answer) expectBody(body string) *answer {
	a.t.Helper()
	if a.body != body {
		a.t.Fatalf("%s answered %.300q, expected %.300q", a.request, a.body, body)
	}
	return a
}

// elements returns the text of every element with the name, in the order of the document.
func (a *answer) elements(name string) []string {
	var found []string
	decoder := xml.NewDecoder(strings.NewReader(a.body))
	for {
		token, err := decoder.Token()
		if err != nil {
			return found
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local == name {
			var value struct {
				Text string `xml:",chardata"`
			}
			decoder.DecodeElement(&value, &start)
			found = append(found, value.Text)
		}
	}
}

func (a *answer) element(name string) string {
	return strings.Join(a.elements(name), ",")
}

// files counts the bodies that the server keeps on the disk.
func (c *client) files() int {
	entries, _ := os.ReadDir(filepath.Join(c.folder, "s3"))
	return len(entries)
}

// Every operation of S3 is either served or refused by its name, and a refused one changes nothing.
func TestRefusesWhatItDoesNotServe(t *testing.T) {
	c := newBucket(t)
	c.do("PUT", "/bucket/key", "kept").expect(200, "")
	paths := map[level]string{serviceLevel: "/", bucketLevel: "/bucket", objectLevel: "/bucket/key"}
	for _, one := range operations {
		if served := services[one.name]; served != nil && served.act != nil {
			continue
		}
		var headers []string
		query := slices.Clone(one.markers)
		for _, name := range one.required {
			if name == copySource {
				headers = append(headers, name, "/bucket/key")
			} else {
				query = append(query, name+"=1")
			}
		}
		target := paths[one.level] + "?x-id=" + one.name
		if one.path != "" {
			target = one.path + "?"
		}
		refused := c.do(one.method, target+"&"+strings.Join(query, "&"), "", headers...)
		if refused.expect(501, "NotImplemented"); one.method != "HEAD" && !strings.Contains(refused.body, one.name) {
			t.Errorf("%s is not named in %s", one.name, refused.body)
		}
	}

	for _, refused := range []struct {
		method, target string
		headers        []string
		lacking        string
	}{
		{"PUT", "/bucket/key?unheard-of", nil, "unheard-of"},
		{"GET", "/bucket?location&policy", nil, "policy"},
		{"PUT", "/bucket/key?partNumber=1", nil, "partNumber"},
		{"PUT", "/bucket/key", []string{"x-amz-tagging", "a=b"}, "x-amz-tagging"},
		{"PUT", "/bucket/key", []string{"x-amz-server-side-encryption", "AES256"}, "x-amz-server-side-encryption"},
		{"PUT", "/bucket/key", []string{"x-amz-write-offset-bytes", "4"}, "x-amz-write-offset-bytes"},
		{"PUT", "/locked", []string{objectLock, "true"}, objectLock},
		{"POST", "/bucket", nil, "PostObject"},
		{"OPTIONS", "/bucket/key", nil, "preflight"},
		{"GET", "/bucket", []string{"Authorization", "AWS key:signature"}, "signature version 2"},
	} {
		request := c.request(refused.method, refused.target, "", refused.headers...)
		if !strings.HasPrefix(request.Header.Get("Authorization"), "AWS ") {
			sign(request, pair, defaultRegion, time.Now())
		}
		if answer := c.send(request).expect(501, "NotImplemented"); !strings.Contains(answer.body, refused.lacking) {
			t.Errorf("%s %s: %q is not named in %s", refused.method, refused.target, refused.lacking, answer.body)
		}
	}
	c.do("PUT", "/unlocked", "", objectLock, "false").expect(200, "")
	c.do("PATCH", "/bucket/key", "").expect(405, "MethodNotAllowed")
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody("kept")
	// S3 ignores parameters that start with x-.
	c.do("GET", "/bucket/key?x-id=GetObject&x-purpose=log", "").expect(200, "").expectBody("kept")
}

func TestErrorsAndPanics(t *testing.T) {
	c := newClient(t)
	missing := c.do("GET", "/bucket/key", "").expect(404, "NoSuchBucket").expectHeaders("Content-Type", "application/xml", "Server", "AmazonS3")
	if missing.element("BucketName") != "bucket" || missing.element("RequestId") != missing.header.Get("x-amz-request-id") || missing.element("RequestId") == "" {
		t.Errorf("incomplete error %s", missing.body)
	}
	c.do("PUT", "/bucket", "").expect(200, "")
	c.do("HEAD", "/bucket/key", "").expect(404, "").expectBody("")
	c.do("GET", "/bucket/"+strings.Repeat("k", 1025), "").expect(400, "KeyTooLongError")

	services["GetBucketLocation"].act = func(*call) error { panic("broken") }
	defer func() { services["GetBucketLocation"].act = getBucketLocation }()
	if broken := c.do("GET", "/bucket?location", "").expect(500, "InternalError"); !strings.Contains(broken.body, "broken") {
		t.Errorf("the cause is missing in %s", broken.body)
	}
	c.do("HEAD", "/bucket", "").expect(200, "")
}

func TestAddresses(t *testing.T) {
	c := newBucket(t)
	// An SDK puts the bucket in front of localhost, unless it is told not to.
	inHost := []string{"Host", "bucket.localhost:9000"}
	c.do("PUT", "/folder/a%20b+c%2Fd", "body", inHost...).expect(200, "")
	c.do("GET", "/bucket/folder/a%20b+c%2Fd", "").expect(200, "").expectBody("body")
	if keys := c.do("GET", "/", "", inHost...).expect(200, "").element("Key"); keys != "folder/a b+c/d" {
		t.Errorf("found the keys %q", keys)
	}
	// Dots and double slashes are part of a key.
	for _, key := range []string{"/bucket//", "/bucket/a/../b", "/bucket/./x", "/bucket/%FF"} {
		c.do("PUT", key, key).expect(200, "")
		c.do("GET", key, "").expect(200, "").expectBody(key)
	}
	c.do("GET", "/", "").expect(200, "")
}

// A client that waits for the go-ahead must get the error in its place, and send nothing.
func TestExpectContinue(t *testing.T) {
	c := newBucket(t)
	ask := func(target string) (*bufio.Reader, net.Conn) {
		connection, err := net.Dial("tcp", c.address)
		if err != nil {
			t.Fatal(err)
		}
		connection.SetDeadline(time.Now().Add(5 * time.Second))
		request := c.request("PUT", target, "body", "Expect", "100-continue", "X-Amz-Content-Sha256", unsigned)
		sign(request, pair, defaultRegion, time.Now())
		fmt.Fprintf(connection, "PUT %s HTTP/1.1\r\nHost: %s\r\nContent-Length: 4\r\n", target, request.Host)
		request.Header.Write(connection)
		io.WriteString(connection, "\r\n")
		return bufio.NewReader(connection), connection
	}
	reader, connection := ask("/missing/key")
	defer connection.Close()
	if line, _ := reader.ReadString('\n'); !strings.Contains(line, "404") {
		t.Errorf("a write to a missing bucket began with %q", line)
	}
	reader, connection = ask("/bucket/key")
	defer connection.Close()
	if line, _ := reader.ReadString('\n'); !strings.Contains(line, "100 Continue") {
		t.Errorf("a good write began with %q", line)
	}
	io.WriteString(connection, "body")
	reader.ReadString('\n')
	if response, err := http.ReadResponse(reader, nil); err != nil || response.StatusCode != 200 {
		t.Errorf("the write ended with %v, %v", response, err)
	}
}

// Large bodies are files for as long as an object or a reader needs them.
func TestFiles(t *testing.T) {
	c := newBucket(t)
	large := strings.Repeat("0123456789", 200_000)
	c.do("PUT", "/bucket/small", "small").expect(200, "")
	if c.files() != 0 {
		t.Error("a small body became a file")
	}
	c.do("PUT", "/bucket/large", large).expect(200, "")
	c.do("PUT", "/bucket/large", large).expect(200, "")
	c.do("PUT", "/bucket/copy", "", copySource, "/bucket/large").expect(200, "")
	c.do("PUT", "/bucket/large", large, "Content-MD5", "AAAAAAAAAAAAAAAAAAAAAA==").expect(400, "BadDigest")
	c.do("GET", "/bucket/large", "", "Range", "bytes=1048570-1048580").expect(206, "").expectBody("01234567890")
	c.do("DELETE", "/bucket/large", "").expect(204, "")
	if c.files() != 1 {
		t.Errorf("%d files are left for one body", c.files())
	}

	request := c.request("GET", "/bucket/copy", "")
	request.Header.Set("X-Amz-Content-Sha256", unsigned)
	sign(request, pair, defaultRegion, time.Now())
	response, err := http.DefaultTransport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	c.do("PUT", "/bucket/copy", "new").expect(200, "")
	if body, err := io.ReadAll(response.Body); err != nil || string(body) != large {
		t.Errorf("a read during an overwrite gave %d bytes, %v", len(body), err)
	}
	for deadline := time.Now().Add(5 * time.Second); c.files() > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d files are left without an object", c.files())
		}
	}

	// Nothing may appear in the folder while Gobag deletes it.
	c.server.Close()
	c.do("PUT", "/bucket/late", large).expect(500, "InternalError")
	if c.files() != 0 {
		t.Error("a closed server wrote a file")
	}
}
