package s3

import (
	"encoding/base64"
	"strings"
	"testing"
)

func encryptionDocument(rule string) string {
	return `<ServerSideEncryptionConfiguration xmlns="` + namespace + `"><Rule>` + rule + "</Rule></ServerSideEncryptionConfiguration>"
}

func byDefault(method, more string) string {
	return "<ApplyServerSideEncryptionByDefault><SSEAlgorithm>" + method + "</SSEAlgorithm>" + more + "</ApplyServerSideEncryptionByDefault>"
}

func blocked(types ...string) string {
	var list strings.Builder
	for _, one := range types {
		list.WriteString("<EncryptionType>" + one + "</EncryptionType>")
	}
	return "<BlockedEncryptionTypes>" + list.String() + "</BlockedEncryptionTypes>"
}

func TestEncryptionInAnswers(t *testing.T) {
	c := newBucket(t)
	shown := func(a *answer) *answer {
		t.Helper()
		return a.expectHeaders(encryptionMethod, managedKeys)
	}
	shown(c.do("PUT", "/bucket/plain", "body").expect(200, ""))
	asked := c.do("PUT", "/bucket/asked", "body", encryptionMethod, managedKeys, encryptionBucketKey, "true").expect(200, "")
	shown(asked).expectHeaders(encryptionBucketKey, "")
	for _, key := range []string{"plain", "asked"} {
		shown(c.do("HEAD", "/bucket/"+key, "").expect(200, ""))
		shown(c.do("GET", "/bucket/"+key, "", "Range", "bytes=0-1").expect(206, "")).expectBody("bo")
	}
	shown(c.do("PUT", "/bucket/copy", "", copySource, "bucket/plain").expect(200, ""))

	begun := c.do("POST", "/bucket/large?uploads", "", encryptionMethod, managedKeys).expect(200, "")
	id := shown(begun).element("UploadId")
	shown(c.do("PUT", partOf("large", id, 1), first).expect(200, ""))
	copied := c.do("PUT", partOf("large", id, 2), "", copySource, "bucket/plain").expect(200, "")
	lines := c.part("large", id, 1, first) + "<Part><PartNumber>2</PartNumber><ETag>" + shown(copied).element("ETag") + "</ETag></Part>"
	shown(c.complete("large", id, lines).expect(200, ""))

	c.do("PUT", "/bucket?acl", "", "x-amz-acl", "public-read-write").expect(200, "")
	shown(c.upload("key", "form", encryptionMethod, managedKeys, "file", "body").expect(204, ""))

	for _, one := range []*answer{
		c.do("GET", "/bucket/plain?attributes", "", wantedAttributes, "ETag").expect(200, ""),
		c.do("GET", "/bucket/missing", "").expect(404, "NoSuchKey"),
		c.do("DELETE", "/bucket/plain", "").expect(204, ""),
	} {
		one.expectHeaders(encryptionMethod, "")
	}
}

// The encryption of a read or a part was settled when the object or the upload began.
func TestEncryptionRefusals(t *testing.T) {
	c := newBucket(t)
	c.put("/bucket/key", "body")
	id := c.start("key")
	for _, one := range []struct{ method, target string }{
		{"GET", "/bucket/key"}, {"HEAD", "/bucket/key"}, {"GET", "/bucket/key?attributes"}, {"PUT", partOf("key", id, 1)},
	} {
		c.do(one.method, one.target, "", encryptionMethod, managedKeys, wantedAttributes, "ETag").expect(400, "InvalidArgument")
	}

	context := base64.StdEncoding.EncodeToString([]byte(`{"team":"a"}`))
	const key, customer = "alias/a", "x-amz-server-side-encryption-customer-algorithm"
	for _, refused := range []struct {
		status         int
		message, shown string // a part of the message, and the ArgumentValue
		headers        []string
	}{
		{400, "The encryption method specified is not supported", "aes256", []string{encryptionMethod, "aes256"}},
		{400, "Value should be either 'true' or 'false'", "", []string{encryptionBucketKey, "yes", encryptionMethod, "aes256"}},
		{400, "requires HTTP header x-amz-server-side-encryption : aws:kms", "", []string{encryptionKey, key}},
		{400, "requires HTTP header x-amz-server-side-encryption : aws:kms", managedKeys, []string{encryptionMethod, managedKeys, encryptionKey, key}},
		{400, "requires HTTP header x-amz-server-side-encryption : aws:kms", managedKeys, []string{encryptionMethod, managedKeys, encryptionContext, context}},
		{400, "shall be Base64-encoded UTF-8 string", "team", []string{encryptionMethod, "aws:kms", encryptionContext, "team"}},
		{400, "is incompatible with the encryption method specified", managedKeys, []string{encryptionMethod, managedKeys, customer, managedKeys}},
		{400, "is incompatible with the encryption method specified", "aws:kms", []string{encryptionMethod, "aws:kms", customer, managedKeys}},
		{400, "only one method is allowed", "", []string{encryptionKey, key, customer, managedKeys}},
		{501, "KMS keys", "", []string{encryptionMethod, "aws:kms", encryptionContext, context, encryptionKey, key}},
		{501, "KMS keys", "", []string{encryptionMethod, "aws:kms:dsse"}},
		{501, "a customer's key", "", []string{customer, managedKeys}},
	} {
		code := map[int]string{400: "InvalidArgument", 501: "NotImplemented"}[refused.status]
		for _, answer := range []*answer{
			c.do("PUT", "/bucket/refused", "body", refused.headers...),
			c.do("PUT", "/bucket/refused", "", append(refused.headers, copySource, "bucket/key")...),
			c.do("POST", "/bucket/refused?uploads", "", refused.headers...),
		} {
			answer.expect(refused.status, code)
			if !strings.Contains(answer.element("Message"), refused.message) || answer.element("ArgumentValue") != refused.shown {
				t.Errorf("%q got %s", refused.headers, answer.body)
			}
		}
	}
	c.do("GET", "/bucket/refused", "").expect(404, "NoSuchKey")
}

func TestBucketEncryption(t *testing.T) {
	c := newBucket(t)
	const off, on = "<BucketKeyEnabled>false</BucketKeyEnabled>", "<BucketKeyEnabled>true</BucketKeyEnabled>"
	expect := func(rule string) {
		t.Helper()
		c.do("GET", "/bucket?encryption", "").expect(200, "").expectBody(xmlHeader + encryptionDocument(rule))
	}
	put := func(document string) *answer { return c.do("PUT", "/bucket?encryption", document) }
	standard := byDefault(managedKeys, "") + off + blocked("SSE-C")
	expect(standard)
	c.do("GET", "/missing?encryption", "").expect(404, "NoSuchBucket")
	c.do("PUT", "/missing?encryption", encryptionDocument("")).expect(404, "NoSuchBucket")
	c.do("DELETE", "/missing?encryption", "").expect(404, "NoSuchBucket")

	c.put("/bucket/key", "body")
	ontoItself := func(headers ...string) *answer {
		return c.do("PUT", "/bucket/key", "", append(headers, copySource, "bucket/key")...)
	}
	ontoItself().expect(400, "InvalidRequest")
	ontoItself(encryptionMethod, managedKeys).expect(200, "")
	put(encryptionDocument(byDefault(managedKeys, ""))).expect(200, "").expectBody("")
	expect(standard)
	ontoItself().expect(200, "") // S3 counts the setting as a change of the object.

	put(encryptionDocument(byDefault(managedKeys, "")+on+blocked("NONE"))).expect(200, "")
	kept := byDefault(managedKeys, "") + on + blocked("NONE")
	for _, refused := range []struct {
		status         int
		code, document string
	}{
		{400, "MissingRequestBodyError", ""},
		{400, "MalformedXML", "<ServerSideEncryptionConfiguration/>"},
		{400, "MalformedXML", encryptionDocument(byDefault(managedKeys, "") + "</Rule><Rule>" + byDefault(managedKeys, ""))},
		{400, "MalformedXML", encryptionDocument(byDefault("AES512", ""))},
		{400, "MalformedXML", encryptionDocument(byDefault(managedKeys, "") + "<Unknown/>")},
		{400, "MalformedXML", encryptionDocument(byDefault(managedKeys, "") + byDefault(managedKeys, ""))},
		{400, "MalformedXML", encryptionDocument("<ApplyServerSideEncryptionByDefault/>")},
		{400, "MalformedXML", encryptionDocument(blocked("SSE-KMS"))},
		{400, "InvalidArgument", encryptionDocument(blocked())},
		{400, "InvalidArgument", encryptionDocument(blocked("SSE-C", "NONE"))},
		{400, "InvalidArgument", encryptionDocument(byDefault(managedKeys, "<KMSMasterKeyID>a</KMSMasterKeyID>"))},
		{501, "NotImplemented", encryptionDocument(byDefault("aws:kms", "<KMSMasterKeyID>a</KMSMasterKeyID>"))},
		{501, "NotImplemented", encryptionDocument(byDefault("aws:kms:dsse", ""))},
	} {
		put(refused.document).expect(refused.status, refused.code)
	}
	expect(kept)
	c.do("DELETE", "/bucket?encryption", "").expect(204, "")
	c.do("DELETE", "/bucket?encryption", "").expect(204, "")
	expect(standard)
}
