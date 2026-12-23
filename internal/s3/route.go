package s3

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const maxKey = 1024

type level int

const (
	serviceLevel level = iota
	bucketLevel
	objectLevel
)

// String is how errors call it.
func (l level) String() string { return []string{"SERVICE", "BUCKET", "OBJECT"}[l] }

// operation is one entry of the table of everything S3 can be asked for.
type operation struct {
	name, method string
	level        level
	path         string   // for the only operation that has a path of its own
	markers      []string // the parts of the query that name the operation
	required     []string // the parameters that it cannot do without, or the header of a copy
	queries      []string
	headers      []string
}

// unmodelled holds what belongs to S3 but not to Amazon's model of it.
var unmodelled = []operation{
	{name: "PostObject", method: http.MethodPost, level: bucketLevel},
}

// action does the work of one operation.
type action func(*call) error

// service is what this server knows about an operation: how to do it, and which of its parameters
// and headers it honours.
type service struct {
	act    action
	inputs []string
}

var services = map[string]*service{}

// ignored holds the headers without a meaning here: there is one account, and nobody pays.
var ignored = []string{"x-amz-expected-bucket-owner", "x-amz-source-expected-bucket-owner", "x-amz-request-payer",
	"x-amz-optional-object-attributes", "content-length", "content-md5", "x-amz-sdk-checksum-algorithm"}

// serve registers an operation. A request with a parameter or header that belongs to the operation
// but is not among the inputs is refused.
func serve(name string, act action, inputs ...string) {
	accept(name, inputs...)
	services[name].act = act
}

// accept adds inputs to an operation that another file serves.
func accept(name string, inputs ...string) {
	if services[name] == nil {
		services[name] = &service{}
	}
	services[name].inputs = append(services[name].inputs, inputs...)
}

type parameter struct{ name, value string }

func (c *call) parameter(name string) (string, bool) {
	for _, one := range c.query {
		if one.name == name {
			return one.value, true
		}
	}
	return "", false
}

func (c *call) header(name string) string { return c.headers.Get(name) }

// locate finds the bucket and the key, in the path or with the bucket in front of ".localhost".
func (c *call) locate() error {
	target := c.request.RequestURI
	if !strings.HasPrefix(target, "/") {
		target = c.request.URL.RequestURI()
	}
	path, query, _ := strings.Cut(target, "?")
	c.path = path

	host := strings.ToLower(c.request.Host)
	if colon := strings.LastIndexByte(host, ':'); colon >= 0 {
		host = host[:colon]
	}
	var bucket string
	bucket, c.inHost = strings.CutSuffix(host, ".localhost")
	key := strings.TrimPrefix(path, "/")
	if !c.inHost {
		bucket, key, _ = strings.Cut(key, "/")
	}
	var bucketError, keyError error
	c.bucket, bucketError = url.PathUnescape(bucket)
	c.key, keyError = url.PathUnescape(key)
	if bucketError != nil || keyError != nil {
		return badRequest("InvalidURI", "Couldn't parse the specified URI.", "URI", path)
	}
	if err := checkKey(c.key); err != nil {
		return err
	}
	return c.parseQuery(query)
}

func checkKey(key string) error {
	if len(key) > maxKey {
		return badRequest("KeyTooLongError", "Your key is too long", "Size", strconv.Itoa(len(key)), "MaxSizeAllowed", strconv.Itoa(maxKey))
	}
	return nil
}

// parseQuery reads the query. An SDK that presigns an address moves headers into it, and S3 takes
// them from there, except for the checksums, which nobody knows before the upload.
func (c *call) parseQuery(raw string) error {
	c.headers = c.request.Header.Clone()
	for part := range strings.SplitSeq(raw, "&") {
		if part == "" {
			continue
		}
		name, value, _ := strings.Cut(part, "=")
		name, nameError := url.QueryUnescape(name)
		value, valueError := url.QueryUnescape(value)
		if nameError != nil || valueError != nil {
			return badRequest("InvalidURI", "Couldn't parse the specified URI.", "URI", raw)
		}
		c.query = append(c.query, parameter{name, value})
		if isMovedHeader(name) && c.headers.Get(name) == "" {
			c.headers.Set(name, value)
		}
	}
	return nil
}

func isMovedHeader(name string) bool {
	lower := strings.ToLower(name)
	return lower == "if-match" || lower == "if-none-match" ||
		strings.HasPrefix(lower, "x-amz-") && !strings.HasPrefix(lower, "x-amz-checksum-") && lower != "x-amz-sdk-checksum-algorithm"
}

func (c *call) level() level {
	switch {
	case c.bucket == "" && c.key == "":
		return serviceLevel
	case c.key == "":
		return bucketLevel
	default:
		return objectLevel
	}
}

// name finds the operation that a request asks for, and how to do it. Nothing touches data before.
func (c *call) name() (action, error) {
	best := -1
	id, _ := c.parameter("x-id")
	for _, table := range [][]operation{operations, unmodelled} {
		for i := range table {
			one := &table[i]
			fit := one.fit(c)
			// The SDKs name an operation in x-id when the rest of the request leaves two.
			if fit > best || fit >= 0 && fit == best && one.name == id {
				c.operation, best = one, fit
			}
		}
	}
	if best < 0 {
		return nil, c.methodNotAllowed()
	}
	served := services[c.operation.name]
	if served == nil || served.act == nil {
		return nil, unsupported(c.operation.name)
	}
	return served.act, c.checkInputs(served.inputs)
}

func (c *call) methodNotAllowed() error {
	return fail(http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource.",
		"Method", c.request.Method, "ResourceType", c.level().String())
}

// fit counts the parts of a request that ask for this operation, or is negative when it asks for
// another one.
func (o *operation) fit(c *call) int {
	if o.method != c.request.Method {
		return -1
	}
	if o.path != "" {
		if o.path == c.path {
			return 1
		}
		return -1
	}
	if o.level != c.level() {
		return -1
	}
	for _, marker := range o.markers {
		name, wanted, hasValue := strings.Cut(marker, "=")
		if value, found := c.parameter(name); !found || hasValue && value != wanted {
			return -1
		}
	}
	for _, name := range o.required {
		if _, found := c.parameter(name); !found && c.header(name) == "" {
			return -1
		}
	}
	return len(o.markers) + len(o.required)
}

// checkInputs refuses a request with a parameter or header that would otherwise be ignored.
func (c *call) checkInputs(inputs []string) error {
	operation := c.operation
	for _, one := range c.query {
		// S3 ignores a parameter that starts with x-, and the signature check reads its own.
		if strings.HasPrefix(strings.ToLower(one.name), "x-") || isMovedHeader(one.name) || c.isSignatureParameter(one.name) {
			continue
		}
		names := func(marker string) bool { name, _, _ := strings.Cut(marker, "="); return name == one.name }
		if !slices.ContainsFunc(operation.markers, names) && !slices.Contains(operation.required, one.name) && !slices.Contains(inputs, one.name) {
			return unsupported("the query parameter " + strconv.Quote(one.name) + " on " + operation.name)
		}
	}
	for _, name := range operation.headers {
		if c.header(name) != "" && !slices.Contains(inputs, name) && !slices.Contains(ignored, name) {
			return unsupported("the header " + name + " on " + operation.name)
		}
	}
	return nil
}
