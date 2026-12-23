package s3

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const formType = "multipart/form-data; boundary=limit"

// upload sends a form without a signature in its headers.
func (c *client) upload(fields ...string) *answer {
	c.t.Helper()
	return c.send(c.request("POST", "/bucket", formBody(fields...), "Content-Type", formType))
}

// formBody takes names and values in turn. A file is written as "file/its name".
func formBody(fields ...string) string {
	var body strings.Builder
	for i := 0; i < len(fields); i += 2 {
		name, file, isFile := strings.Cut(fields[i], "/")
		fmt.Fprintf(&body, "--limit\r\nContent-Disposition: form-data; name=%q", name)
		if isFile {
			fmt.Fprintf(&body, "; filename=%q\r\nContent-Type: image/png", file)
		}
		body.WriteString("\r\n\r\n" + fields[i+1] + "\r\n")
	}
	return body.String() + "--limit--\r\n"
}

func encodePolicy(expires time.Time, conditions string) string {
	return base64.StdEncoding.EncodeToString([]byte(`{"expiration": "` + expires.UTC().Format("2006-01-02T15:04:05.000Z") + `", "conditions": [` + conditions + "]}"))
}

// signForm adds the fields of version 4 to a form with a policy.
func signForm(pair Credentials, policy string, fields ...string) []string {
	now := time.Now().UTC()
	s := signature{accessKey: pair.AccessKeyID, day: now.Format("20060102"), region: defaultRegion, service: "s3"}
	return append([]string{"policy", policy, "x-amz-algorithm", signatureV4, "x-amz-credential", pair.AccessKeyID + "/" + s.scope(),
		"x-amz-date", now.Format(signatureTime), "x-amz-signature", hex.EncodeToString(hash256(s.signingKey(pair.SecretAccessKey), policy))}, fields...)
}

const signatureConditions = `, ["starts-with", "$x-amz-algorithm", ""], ["starts-with", "$x-amz-credential", ""], ["starts-with", "$x-amz-date", ""]`

func TestForms(t *testing.T) {
	c := newBucket(t)
	soon := time.Now().Add(time.Minute)
	policy := encodePolicy(soon, `{"bucket": "bucket"}, ["starts-with", "$key", "folder/"], {"Content-Type": "text/plain"}, {"x-amz-meta-color": "=?UTF-8?B?YWJj?="},
		{"acl": "public-read"}, ["eq", "$success_action_status", "201"], ["content-length-range", 1, 10]`+signatureConditions)
	fields := []string{"key", "folder/${filename}", "content-type", "text/plain", "x-amz-meta-color", "=?UTF-8?B?YWJj?=", "acl", "public-read", "success_action_status", "201",
		"x-ignore-me", "anything", `file/C:\pictures\a b.png`, "content"}
	sent := c.upload(signForm(pair, policy, fields...)...).expect(201, "")
	if sent.element("Key") != "folder/a b.png" || sent.element("Bucket") != "bucket" || sent.element("ETag") != sent.header.Get("ETag") ||
		sent.element("Location") != "http://"+c.address+"/bucket/folder%2Fa%20b.png" || sent.header.Get("Location") != sent.element("Location") {
		t.Errorf("unexpected answer %v %s", sent.header, sent.body)
	}
	c.send(c.request("GET", "/bucket/folder/a%20b.png", "")).expect(200, "").expectBody("content").
		expectHeaders("Content-Type", "text/plain", "x-amz-meta-color", "=?UTF-8?B?YWJj?=")

	// Everything the policy does not say is refused, and nothing is stored.
	refuse := func(status int, code, message string, form ...string) {
		t.Helper()
		if refused := c.upload(form...).expect(status, code); !strings.HasPrefix(refused.element("Message"), message) {
			t.Errorf("unexpected refusal %s", refused.body)
		}
	}
	change := func(name, value string) []string {
		changed := signForm(pair, policy, fields...)
		changed[slices.Index(changed, name)+1] = value
		return changed
	}
	refuse(403, "SignatureDoesNotMatch", "", change("policy", encodePolicy(soon, `{"bucket": "bucket"}`))...)
	refuse(403, "SignatureDoesNotMatch", "", change("x-amz-signature", strings.Repeat("0", 64))...)
	refuse(403, "AccessDenied", `Invalid according to Policy: Policy Condition failed: ["starts-with", "$key", "folder/"]`, change("key", "elsewhere")...)
	refuse(403, "AccessDenied", `Invalid according to Policy: Policy Condition failed: ["eq", "$acl", "public-read"]`, change("acl", "private")...)
	refuse(403, "AccessDenied", `Invalid according to Policy: Policy Condition failed: ["starts-with", "$x-amz-server-side-encryption", ""]`,
		signForm(pair, encodePolicy(soon, `["starts-with", "$x-amz-server-side-encryption", ""]`), "key", "a", "file/a", "a")...)
	refuse(403, "AccessDenied", "Invalid according to Policy: Extra input fields: Cache-Control", append([]string{"Cache-Control", "no-store"}, change("acl", "public-read")...)...)
	refuse(403, "AccessDenied", "Invalid according to Policy: Policy Condition failed: ", append([]string{"ACL", "private"}, change("acl", "public-read")...)...)
	refuse(400, "EntityTooLarge", "", change(`file/C:\pictures\a b.png`, "more than ten")...)
	refuse(400, "EntityTooSmall", "", change(`file/C:\pictures\a b.png`, "")...)
	refuse(403, "AccessDenied", "Invalid according to Policy: Policy expired.", signForm(pair, encodePolicy(time.Now(), ""), "key", "a", "file/a", "a")...)
	for _, invalid := range []string{"{", `{"conditions": []}`, `{"expiration": "2100-01-01T00:00:00Z"}`, `{"Expiration": "2100-01-01T00:00:00Z", "conditions": []}`, `{"expiration": "tomorrow", "conditions": []}`} {
		refuse(400, "InvalidPolicyDocument", "Invalid Policy: ", signForm(pair, base64.StdEncoding.EncodeToString([]byte(invalid)), "key", "a", "file/a", "a")...)
	}
	for _, invalid := range []string{"{}", `{"key": "a", "acl": "b"}`, `{"key": 1}`, `["eq", "$key"]`, `["content-length-range", 0]`, `["content-length-range", -1, 0]`, `"key"`} {
		refuse(400, "InvalidPolicyDocument", "Invalid Policy: ", signForm(pair, encodePolicy(soon, invalid), "key", "a", "file/a", "a")...)
	}
	// The secret of another pair is unknown, but its policy counts.
	stranger := Credentials{"another", "secret"}
	c.upload(signForm(stranger, policy, fields...)...).expect(201, "")
	// A second value of a field is not checked, and so not used.
	twice := append([]string{"acl", "public-read"}, change("acl", "private")...)
	c.upload(twice...).expect(201, "")
	c.send(c.request("GET", "/bucket/folder/a%20b.png", "")).expect(200, "")
	refuse(403, "AccessDenied", "Invalid according to Policy: Policy expired.", signForm(stranger, encodePolicy(time.Now(), ""), "key", "a", "file/a", "a")...)

	older := encodePolicy(soon, `{"bucket": "bucket"}, {"key": "older"}`)
	c.upload("key", "older", "AWSAccessKeyId", pair.AccessKeyID, "signature", signOlder(pair.SecretAccessKey, older), "policy", older, "file/a", "older").expect(204, "").expectBody("")
	refuse(403, "SignatureDoesNotMatch", "", "key", "older", "AWSAccessKeyId", pair.AccessKeyID, "signature", "wrong", "policy", older, "file/a", "a")
	if missing := c.upload("key", "older", "AWSAccessKeyId", pair.AccessKeyID, "policy", older, "file/a", "a").expect(400, "InvalidArgument"); missing.element("ArgumentName") != "Signature" {
		t.Errorf("unexpected refusal %s", missing.body)
	}
	refuse(403, "AccessDenied", "Access Denied", "key", "older", "policy", older, "file/a", "a")
	refuse(403, "AccessDenied", "Access Denied", "key", "older", "file/a", "a")
	c.do("GET", "/bucket/older", "").expect(200, "").expectBody("older").expectHeaders("Content-Type", defaultType)
	if keys := c.do("GET", "/bucket", "").expect(200, "").elements("Key"); !slices.Equal(keys, []string{"folder/a b.png", "older"}) {
		t.Errorf("a refused form left the keys %q", keys)
	}
}

// This form is printed in the Amazon S3 API Reference, under "Example: Browser-Based Upload using HTTP
// POST".
func TestPublishedForm(t *testing.T) {
	c := newClient(t)
	c.do("PUT", "/sigv4examplebucket", "").expect(200, "")
	c.server.now = func() time.Time { return time.Date(2015, 12, 29, 0, 0, 0, 0, time.UTC) }
	policy := base64.StdEncoding.EncodeToString([]byte(strings.ReplaceAll(`{ "expiration": "2015-12-30T12:00:00.000Z",
  "conditions": [
    {"bucket": "sigv4examplebucket"},
    ["starts-with", "$key", "user/user1/"],
    {"acl": "public-read"},
    {"success_action_redirect": "http://sigv4examplebucket.s3.amazonaws.com/successful_upload.html"},
    ["starts-with", "$Content-Type", "image/"],
    {"x-amz-meta-uuid": "14365123651274"},
    {"x-amz-server-side-encryption": "AES256"},
    ["starts-with", "$x-amz-meta-tag", ""],

    {"x-amz-credential": "AKIAIOSFODNN7EXAMPLE/20151229/us-east-1/s3/aws4_request"},
    {"x-amz-algorithm": "AWS4-HMAC-SHA256"},
    {"x-amz-date": "20151229T000000Z" }
  ]
}`, "\n", "\r\n")))
	fields := []string{"key", "user/user1/${filename}", "acl", "public-read", "success_action_redirect", "http://sigv4examplebucket.s3.amazonaws.com/successful_upload.html",
		"Content-Type", "image/jpeg", "x-amz-meta-uuid", "14365123651274", "x-amz-server-side-encryption", "AES256",
		"X-Amz-Credential", "AKIAIOSFODNN7EXAMPLE/20151229/us-east-1/s3/aws4_request", "X-Amz-Algorithm", signatureV4, "X-Amz-Date", "20151229T000000Z",
		"x-amz-meta-tag", "", "Policy", policy, "X-Amz-Signature", "8afdbf4008c03f22c2cd3cdb72e4afbb1f6a588f3255ac628749a66d7f09699e", "file/MyFilename.jpg", "picture"}
	upload := func() *answer {
		return c.send(c.request("POST", "/", formBody(fields...), "Content-Type", formType, "Host", "sigv4examplebucket.localhost"))
	}
	upload().expect(303, "").expectHeaders(encryptionMethod, managedKeys)
	fields[1] = "user/user2/${filename}"
	upload().expect(403, "AccessDenied")
}

func TestFormBodies(t *testing.T) {
	c := newBucket(t)
	c.do("PUT", "/bucket?acl", "", "x-amz-acl", "public-read-write").expect(200, "")
	send := func(body string, headers ...string) *answer {
		return c.send(c.request("POST", "/bucket", body, append([]string{"Content-Type", formType}, headers...)...))
	}

	// Everyone may write here, so that a form needs no signature.
	c.upload("key", "plain", "file", "body").expect(204, "").expectBody("").expectHeaders("ETag", `"841a2d689ad86bd1611447453c22c6fc"`, "x-amz-checksum-type", fullObject)
	c.upload("key", "${filename}", "success_action_status", "200", "file", "body").expect(200, "").expectBody("")
	c.do("GET", "/bucket/$%7Bfilename%7D", "").expect(200, "").expectBody("body")
	c.upload("key", "plain", "success_action_status", "404", "redirect", "/relative", "file", "body").expect(204, "")
	for page, next := range map[string]string{"https://example.com/done": "https://example.com/done?", "http://example.com/?from=form": "http://example.com/?from=form&"} {
		c.upload("key", "a/b", "success_action_status", "201", "success_action_redirect", page, "file", "body").expect(303, "").
			expectHeaders("Location", next+"bucket=bucket&key=a%2Fb&etag=%22841a2d689ad86bd1611447453c22c6fc%22")
	}
	// The browser may be sent on to the bucket or to an object in it.
	for _, next := range []string{"/bucket", "/bucket?list-type=2", "/bucket/a/b"} {
		separator := "?"
		if strings.Contains(next, "?") {
			separator = "&"
		}
		c.do("GET", next+separator+"bucket=bucket&key=a%2Fb&etag=%22841a2d689ad86bd1611447453c22c6fc%22", "").expect(200, "")
	}
	c.upload("key", "summed", "x-amz-checksum-crc32", "AAAAAA==", "file", "body").expect(400, "BadDigest")
	sum := newSums("CRC32")
	sum.Write([]byte("body"))
	c.upload("key", "summed", "x-amz-checksum-crc32", sum.result().Value, "Content-Disposition", "a名é", "x-amz-storage-class", "STANDARD_IA", "file", "body").
		expect(204, "").expectHeaders("x-amz-checksum-crc32", sum.result().Value)
	c.do("HEAD", "/bucket/summed", "").expect(200, "").expectHeaders("Content-Disposition", "a \xe9", "x-amz-storage-class", "STANDARD_IA")

	for _, refused := range []struct {
		code string
		body string
	}{
		{"InvalidArgument", formBody("file", "body")},
		{"InvalidArgument", formBody("key", "", "file", "body")},
		{"InvalidArgument", formBody("key", "refused")},
		{"InvalidArgument", formBody("key", "refused", "file", "body", "file", "body")},
		{"KeyTooLongError", formBody("key", strings.Repeat("k", 1025), "file", "body")},
		{"InvalidStorageClass", formBody("key", "refused", "x-amz-storage-class", "COLD", "file", "body")},
		{"MalformedPOSTRequest", "body"},
		{"MalformedPOSTRequest", strings.TrimSuffix(formBody("key", "refused", "file", strings.Repeat("b", 2<<20)), "--limit--\r\n")},
	} {
		send(refused.body).expect(400, refused.code)
	}
	for _, field := range []string{"x-amz-tagging", "x-amz-object-lock-event-hold"} {
		if refused := c.upload("key", "refused", field, "a", "file", "body").expect(501, "NotImplemented"); !strings.Contains(refused.body, field) {
			t.Errorf("%s is not named in %s", field, refused.body)
		}
	}
	send("key=refused", "Content-Type", "application/x-www-form-urlencoded").expect(405, "MethodNotAllowed")
	send("key=refused", "Content-Type", "text/plain").expect(412, "PreconditionFailed")
	c.do("GET", "/bucket/refused", "").expect(404, "NoSuchKey")

	// S3 takes 20 KB in front of the content of the file.
	padded := func(size int) *answer {
		body := formBody("key", "padded", "x-ignore-me", "", "file/a", "body")
		missing := size - strings.Index(body, "body\r\n--limit--")
		return send(strings.Replace(body, "x-ignore-me\"\r\n\r\n", "x-ignore-me\"\r\n\r\n"+strings.Repeat("p", missing), 1))
	}
	padded(20480).expect(204, "")
	padded(20481).expect(400, "MalformedPOSTRequest")

	// A large file is one file on the disk while an object has it, and none when it is refused.
	large := strings.Repeat("0123456789", 200_000)
	c.upload("key", "large", "file", large).expect(204, "")
	c.do("GET", "/bucket/large", "").expect(200, "").expectBody(large)
	c.upload("key", "large", "file", large).expect(204, "")
	c.upload("key", "large", "x-amz-checksum-crc32", "AAAAAA==", "file", large).expect(400, "BadDigest")
	c.upload("key", "large", "file", large, "file", large).expect(400, "InvalidArgument")
	c.upload("key", "large", "if-none-match", "*", "file", large).expect(412, "PreconditionFailed")
	if c.files() != 1 {
		t.Errorf("%d files are left for one object", c.files())
	}
	c.do("DELETE", "/bucket/large", "").expect(204, "")
	if c.files() != 0 {
		t.Errorf("%d files are left without an object", c.files())
	}
}
