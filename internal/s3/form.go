package s3

import (
	"crypto/hmac"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"unicode"
)

// maxFields is what a form may hold in front of the content of its file.
const maxFields = 20 << 10

var (
	formFields      = []string{"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Signature"}
	olderFormFields = []string{"AWSAccessKeyId", "Signature"}
)

// form is the body by which a web page uploads a file: fields, which stand for the headers of other
// uploads, and then the file.
type form struct {
	reader *multipart.Reader
	fields []parameter
	file   *multipart.Part
}

func init() {
	serve("PostObject", postObject)
	// A redirect adds these three to the address of the next page, which may be the bucket or, as in
	// Amazon's own example, an object in it.
	for _, name := range []string{"GetObject", "HeadObject", "ListObjects", "ListObjectsV2"} {
		accept(name, "bucket", "key", "etag")
	}
}

func postObject(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	sent, err := c.readForm()
	if err != nil {
		return err
	}
	if err := sent.require("key"); err != nil {
		return err
	}
	c.key = sent.field("key")
	if c.key == "" {
		return invalidArgument("User key must have a length greater than 0.", "key", "")
	}
	if err := checkKey(c.key); err != nil {
		return err
	}
	if err := c.authenticateForm(sent); err != nil {
		return err
	}
	sizes := sizeRange{0, maxUpload}
	if sent.has("policy") {
		if sizes, err = sent.checkPolicy(c.server.now()); err != nil {
			return err
		}
	}
	if sent.has(tagging) {
		return unsupported("the form field " + tagging) // S3 documents only the field without the prefix.
	}

	// From here on it is an upload like any other.
	c.operation = &operations[slices.IndexFunc(operations, func(one operation) bool { return one.name == "PutObject" })]
	c.headers = sent.headers()
	if err := c.checkInputs(services["PutObject"].inputs); err != nil {
		return err
	}
	allowed, err := c.writeCondition()
	if err != nil {
		return err
	}
	written := &object{Key: c.key}
	if err := c.describe(written); err != nil {
		return err
	}
	if sent.has("tagging") {
		if written.Tags, err = formTags(sent.field("tagging")); err != nil {
			return err
		}
	}
	for _, one := range sent.fields {
		// Unlike in a header, S3 takes the metadata of a form literally.
		if name, isMetadata := strings.CutPrefix(strings.ToLower(one.name), metadataPrefix); isMetadata {
			written.Metadata[name] = one.value
		}
	}

	writer := &pieceWriter{pieces: &c.server.store.pieces}
	defer writer.discard()
	body, err := c.receiveFile(sent, writer)
	if err != nil {
		return err
	}
	if err := sizes.check(body.size); err != nil {
		return err
	}
	if err := c.keep(bucket, written, writer, body, allowed); err != nil {
		return err
	}
	return c.answerForm(sent, quote(written.ETag))
}

// readForm reads the fields up to the file.
func (c *call) readForm() (*form, error) {
	kind, parameters, _ := mime.ParseMediaType(c.request.Header.Get("Content-Type"))
	switch {
	case kind == "application/x-www-form-urlencoded":
		return nil, c.methodNotAllowed()
	case kind != "multipart/form-data":
		return nil, preconditionFailed("Bucket POST must be of the enclosure-type multipart/form-data")
	case c.request.ContentLength < 0:
		return nil, unimplementedHeader("Transfer-Encoding")
	}
	if err := checkSize(c.request.ContentLength); err != nil {
		return nil, err
	}
	head := &io.LimitedReader{R: c.request.Body, N: maxFields}
	// A policy checks the bucket that the form was sent to, whatever the form says.
	sent := &form{reader: multipart.NewReader(head, parameters["boundary"]), fields: []parameter{{"bucket", c.bucket}}}
	for {
		part, err := sent.reader.NextRawPart()
		if err == io.EOF && head.N > 0 {
			return nil, wrongFileCount("0")
		}
		if err != nil {
			return nil, malformedForm()
		}
		if strings.EqualFold(part.FormName(), "file") {
			head.N = math.MaxInt64
			sent.file = part
			break
		}
		value, err := io.ReadAll(part)
		if err != nil {
			return nil, malformedForm()
		}
		// Of two fields with one name only the first counts, or the policy would check one and the upload use the other.
		if !sent.has(part.FormName()) {
			sent.fields = append(sent.fields, parameter{part.FormName(), string(value)})
		}
	}
	_, disposition, _ := mime.ParseMediaType(sent.file.Header.Get("Content-Disposition"))
	// Some browsers send the whole path.
	if name := disposition["filename"]; name != "" {
		name = name[strings.LastIndexAny(name, `/\`)+1:]
		for i := range sent.fields {
			sent.fields[i].value = strings.ReplaceAll(sent.fields[i].value, "${filename}", name)
		}
	}
	return sent, nil
}

func malformedForm() error {
	return badRequest("MalformedPOSTRequest", "The body of your POST request is not well-formed multipart/form-data.")
}

func wrongFileCount(count string) error {
	return invalidArgument("POST requires exactly one file upload per request.", "file", count)
}

func (f *form) has(name string) bool {
	return slices.ContainsFunc(f.fields, func(one parameter) bool { return strings.EqualFold(one.name, name) })
}

func (f *form) field(name string) string {
	for _, one := range f.fields {
		if strings.EqualFold(one.name, name) {
			return one.value
		}
	}
	return ""
}

func (f *form) require(names ...string) error {
	for _, name := range names {
		if !f.has(name) {
			return invalidArgument("Bucket POST must contain a field named '"+name+"'.  If it is specified, please check the order of the fields.", name, "")
		}
	}
	return nil
}

// authenticateForm checks the signature of a form, which covers its policy. A form without one needs a
// bucket that everyone may write to.
func (c *call) authenticateForm(sent *form) error {
	policy := sent.field("policy")
	switch {
	case slices.ContainsFunc(formFields, sent.has):
		if err := sent.require(append(formFields, "policy")...); err != nil {
			return err
		}
		if algorithm := sent.field("X-Amz-Algorithm"); algorithm != signatureV4 {
			return invalidArgument(`X-Amz-Algorithm only supports "AWS4-HMAC-SHA256"`, "X-Amz-Algorithm", algorithm)
		}
		if credential := sent.field("X-Amz-Credential"); !c.signature.read(credential, "", sent.field("X-Amz-Signature")) {
			return invalidArgument(`the Credential is mal-formed; expecting "<YOUR-AKID>/YYYYMMDD/REGION/SERVICE/aws4_request".`, "X-Amz-Credential", credential)
		}
		expected := hex.EncodeToString(hash256(c.signature.signingKey(c.server.credentials.SecretAccessKey), policy))
		if c.isOurs() && !hmac.Equal([]byte(expected), []byte(c.signature.value)) {
			return c.signature.mismatch(policy)
		}
	case slices.ContainsFunc(olderFormFields, sent.has):
		if err := sent.require(append(olderFormFields, "policy")...); err != nil {
			return err
		}
		c.signature = signature{accessKey: sent.field("AWSAccessKeyId"), value: sent.field("Signature"), region: defaultRegion}
		if c.isOurs() && !c.signature.matchesOlder(c.server.credentials.SecretAccessKey, policy) {
			return c.signature.mismatch(policy)
		}
	case c.signature.accessKey == "":
		return c.checkGrants()
	}
	return nil
}

// headers returns the fields as the headers of an upload that is not a form.
func (f *form) headers() http.Header {
	headers := http.Header{}
	for _, one := range f.fields {
		name, value := one.name, one.value
		if strings.EqualFold(name, "acl") {
			name = "x-amz-acl"
		}
		if slices.ContainsFunc(systemHeaders, func(header string) bool { return strings.EqualFold(header, name) }) {
			value = latin1(value)
		}
		headers.Set(name, value)
	}
	return headers
}

// latin1 returns a value as S3 puts it into a header, with a space for what the header cannot hold.
func latin1(value string) string {
	var encoded []byte
	for _, one := range value {
		if one > unicode.MaxLatin1 {
			one = ' '
		}
		encoded = append(encoded, byte(one))
	}
	return string(encoded)
}

// receiveFile reads the file, which must be the only one, into a writer.
func (c *call) receiveFile(sent *form, into io.Writer) (received, error) {
	var result received
	claimed, err := c.claimedChecksum()
	if err != nil {
		return result, err
	}
	algorithm := defaultChecksum
	if claimed.algorithm != nil {
		algorithm = claimed.name
	}
	sums := newSums(algorithm)
	result.size, err = io.CopyBuffer(io.MultiWriter(sums, into), sent.file, make([]byte, copyBuffer))
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return result, malformedForm()
	}
	if err != nil {
		return result, err
	}
	for {
		part, err := sent.reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return result, malformedForm()
		}
		if strings.EqualFold(part.FormName(), "file") {
			return result, wrongFileCount("2")
		}
	}
	result.md5, result.checksum = sums.md5.Sum(nil), sums.result()
	return result, claimed.check(result.checksum)
}

// answerForm tells the page what it asked to hear, or sends the browser on to another one.
func (c *call) answerForm(sent *form, etag string) error {
	location := "http://" + c.request.Host + strings.TrimSuffix(c.path, "/") + "/" + encode(c.key)
	c.set("Location", location)
	for _, name := range []string{"success_action_redirect", "redirect"} {
		// S3 ignores what is not an address.
		if next := sent.field(name); strings.HasPrefix(next, "http://") || strings.HasPrefix(next, "https://") {
			separator := "?"
			if strings.Contains(next, "?") {
				separator = "&"
			}
			c.set("Location", next+separator+"bucket="+encode(c.bucket)+"&key="+encode(c.key)+"&etag="+encode(etag))
			c.begin(http.StatusSeeOther)
			return nil
		}
	}
	switch sent.field("success_action_status") {
	case "200":
		c.begin(http.StatusOK)
	case "201":
		return c.writeWith(http.StatusCreated, struct {
			XMLName          xml.Name `xml:"PostResponse"`
			Location, Bucket string
			Key              text
			ETag             string
		}{Location: location, Bucket: c.bucket, Key: text(c.key), ETag: etag})
	default:
		c.begin(http.StatusNoContent)
	}
	return nil
}
