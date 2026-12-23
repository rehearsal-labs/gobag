package s3

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// failure is what S3 answers in place of a result.
type failure struct {
	status        int
	code, message string
	details       []string // name and value of each further element, in turn
}

func (f *failure) Error() string { return f.code + ": " + f.message }

func fail(status int, code, message string, details ...string) *failure {
	return &failure{status, code, message, details}
}

func badRequest(code, message string, details ...string) *failure {
	return fail(http.StatusBadRequest, code, message, details...)
}

func invalidArgument(message, name, value string) *failure {
	return badRequest("InvalidArgument", message, "ArgumentName", name, "ArgumentValue", value)
}

func malformedXML() *failure {
	return badRequest("MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema")
}

func noSuchBucket(name string) *failure {
	return fail(http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist", "BucketName", name)
}

func noSuchKey(key string) *failure {
	return fail(http.StatusNotFound, "NoSuchKey", "The specified key does not exist.", "Key", key)
}

func preconditionFailed(condition string) *failure {
	return fail(http.StatusPreconditionFailed, "PreconditionFailed",
		"At least one of the pre-conditions you specified did not hold", "Condition", condition)
}

// unsupported refuses what AWS has and this server lacks.
func unsupported(lacking string) *failure {
	return fail(http.StatusNotImplemented, "NotImplemented",
		"Gobag refused this request and changed nothing, because its S3 server does not support "+lacking+". Run this test against S3 itself.")
}

// unimplementedHeader is AWS's own refusal of a header or of its value.
func unimplementedHeader(name string, details ...string) *failure {
	return fail(http.StatusNotImplemented, "NotImplemented",
		"A header you provided implies functionality that is not implemented", append([]string{"Header", name}, details...)...)
}

func (c *call) writeFailure(f *failure) {
	if f.status == http.StatusNotModified {
		c.begin(f.status)
		return
	}
	if header := c.answer.Header(); header[deleteMarker] == nil {
		delete(header, versionID) // An error names a version only when that is a delete marker.
	}
	var body bytes.Buffer
	body.WriteString(xmlHeader + "<Error>")
	details := append([]string{"Code", f.code, "Message", f.message}, f.details...)
	for i := 0; i < len(details); i += 2 {
		fmt.Fprintf(&body, "<%s>%s</%[1]s>", details[i], escape(details[i+1]))
	}
	fmt.Fprintf(&body, "<RequestId>%s</RequestId><HostId>%s</HostId></Error>", c.id, strings.Join(c.answer.Header()["x-amz-id-2"], ""))
	c.set("Content-Type", "application/xml")
	if c.request.Method == http.MethodHead {
		c.begin(f.status)
		return
	}
	c.set("Content-Length", strconv.Itoa(body.Len()))
	c.begin(f.status)
	c.answer.Write(body.Bytes())
	http.NewResponseController(c.answer).Flush()
}

func drain(body io.Reader) { io.Copy(io.Discard, body) }
