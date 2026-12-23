package s3

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func location(name string) string {
	return "<CreateBucketConfiguration><LocationConstraint>" + name + "</LocationConstraint></CreateBucketConfiguration>"
}

func TestBuckets(t *testing.T) {
	c := newClient(t)
	c.do("PUT", "/first", "").expect(200, "").expectHeaders("Location", "/first", "x-amz-bucket-arn", "arn:aws:s3:::first")
	c.do("PUT", "/first/key", "").expect(200, "")
	c.do("PUT", "/first", "").expect(200, "") // us-east-1 lets the owner create it again.
	c.do("HEAD", "/first/key", "").expect(200, "")
	c.do("DELETE", "/first", "").expect(409, "BucketNotEmpty")
	for _, name := range []string{"ab", "Upper", "under_score", "two..dots", "-dash", "127.0.0.1", "xn--name", strings.Repeat("a", 64)} {
		c.do("PUT", "/"+name, "").expect(400, "InvalidBucketName")
	}
	c.do("PUT", "/broken", "<Create").expect(400, "MalformedXML")
	c.do("PUT", "/broken", location("us-east-1")).expect(400, "InvalidLocationConstraint")
	c.do("PUT", "/broken", location("nowhere")).expect(400, "InvalidLocationConstraint")

	ireland, local := *c, *c
	ireland.region, local.region = "eu-west-1", "auto"
	ireland.do("PUT", "/broken", "").expect(400, "IllegalLocationConstraintException")
	ireland.do("PUT", "/broken", location("us-west-2")).expect(400, "IllegalLocationConstraintException")
	ireland.do("PUT", "/ireland", location("eu-west-1")).expect(200, "").expectHeaders("Location", "http://ireland."+c.address+"/")
	ireland.do("PUT", "/ireland", location("eu-west-1")).expect(409, "BucketAlreadyOwnedByYou")
	ireland.do("PUT", "/older", location("EU")).expect(200, "")
	local.do("PUT", "/local", "").expect(200, "")
	c.do("HEAD", "/ireland", "").expect(200, "").expectHeaders("x-amz-bucket-region", "eu-west-1")
	for name, constraint := range map[string]string{"first": "", "ireland": "eu-west-1", "older": "EU", "local": "auto"} {
		if found := c.do("GET", "/"+name+"?location", "").expect(200, "").element("LocationConstraint"); found != constraint {
			t.Errorf("%s is in %q, expected %q", name, found, constraint)
		}
	}

	if names := c.do("GET", "/", "").expect(200, "").element("Name"); names != "first,ireland,local,older" {
		t.Errorf("found the buckets %s", names)
	}
	page := c.do("GET", "/?max-buckets=2", "").expect(200, "")
	rest := c.do("GET", "/?max-buckets=2&continuation-token="+page.element("ContinuationToken"), "").expect(200, "")
	if found := page.element("Name") + " " + rest.element("Name") + rest.element("ContinuationToken"); found != "first,ireland local,older" {
		t.Errorf("found the pages %s", found)
	}
	if names := c.do("GET", "/?bucket-region=eu-west-1&prefix=o", "").expect(200, "").element("Name"); names != "older" {
		t.Errorf("found the buckets %s", names)
	}
	c.do("GET", "/?bucket-region=x", "").expect(400, "InvalidArgument")

	c.do("DELETE", "/first/key", "").expect(204, "")
	c.do("DELETE", "/first", "").expect(204, "")
	c.do("HEAD", "/first", "").expect(404, "")
	c.do("DELETE", "/first", "").expect(404, "NoSuchBucket")
	c.do("PUT", "/first/key", "").expect(404, "NoSuchBucket")
}

func TestMetadata(t *testing.T) {
	c := newBucket(t)
	headers := []string{"Cache-Control", "no-cache", "Content-Disposition", "inline", "Content-Language", "de", "Content-Type", "text/plain",
		"Expires", "tomorrow", "x-amz-website-redirect-location", "/other", "x-amz-storage-class", "STANDARD_IA", "x-amz-meta-Color", "blue"}
	c.do("PUT", "/bucket/key", "body", headers...).expect(200, "")
	c.do("HEAD", "/bucket/key", "").expect(200, "").expectHeaders(headers...).expectHeaders("Content-Length", "4", "Accept-Ranges", "bytes")
	c.do("PUT", "/bucket/key", "body").expect(200, "")
	c.do("GET", "/bucket/key", "").expect(200, "").expectHeaders("Content-Type", "binary/octet-stream", "Cache-Control", "", "x-amz-meta-color", "", "x-amz-storage-class", "")

	// S3 decodes the form of RFC 2047, and gives back in it what is not plain ASCII.
	for sent, returned := range map[string]string{
		"=?UTF-8?Q?actually-ascii?=": "actually-ascii",
		"=?UTF-8?B?w4RNw4Q=?=":       "=?UTF-8?Q?=C3=84M=C3=84?=",
		"Hello World\u00e9":          "=?UTF-8?Q?Hello_World=C3=A9?=",
		"Hello World\xe9":            "=?UTF-8?Q?Hello_World=C3=A9?=",
		"a_b=c?":                     "a_b=c?",
	} {
		c.do("PUT", "/bucket/key", "", "x-amz-meta-text", sent).expect(200, "")
		c.do("HEAD", "/bucket/key", "").expectHeaders("x-amz-meta-text", returned)
	}
	// The form in which the body travelled is no property of the object. The rest stays as it was sent.
	for sent, returned := range map[string]string{"deflate, gzip": "deflate, gzip", "gzip, aws-chunked": "gzip", "aws-chunked, gzip": "gzip", "aws-chunked": ""} {
		c.do("PUT", "/bucket/key", "", "Content-Encoding", sent).expect(200, "")
		c.do("HEAD", "/bucket/key", "").expectHeaders("Content-Encoding", returned)
	}
	c.do("PUT", "/bucket/key", "", "x-amz-meta-long", strings.Repeat("a", 2045)).expect(400, "MetadataTooLarge")
	c.do("PUT", "/bucket/key", "", "x-amz-storage-class", "FAST").expect(400, "InvalidStorageClass")
	c.do("PUT", "/bucket/frozen", "", "x-amz-storage-class", "GLACIER").expect(200, "")
	c.do("GET", "/bucket/frozen", "").expect(403, "InvalidObjectState")
}

func TestReads(t *testing.T) {
	c := newBucket(t)
	written := c.do("PUT", "/bucket/key", "0123456789").expect(200, "")
	etag, modified := written.header.Get("ETag"), c.do("HEAD", "/bucket/key", "").header.Get("Last-Modified")
	for wanted, found := range map[string]string{
		"bytes=2-4": "234 2-4", "bytes=8-": "89 8-9", "bytes=-3": "789 7-9", "bytes=5-100": "56789 5-9", "bytes=-100": "0123456789 0-9",
		// S3 answers what it cannot read with the whole object.
		"bytes=4-2": "0123456789", "bytes=1-2,4-5": "0123456789", "bytes=x-2": "0123456789", "lines=1-2": "0123456789",
	} {
		body, part, partial := strings.Cut(found, " ")
		status := 200
		if partial {
			status, part = 206, "bytes "+part+"/10"
		}
		c.do("GET", "/bucket/key", "", "Range", wanted).expect(status, "").expectBody(body).expectHeaders("Content-Range", part)
	}
	for _, wanted := range []string{"bytes=10-", "bytes=10-20", "bytes=-0"} {
		if refused := c.do("GET", "/bucket/key", "", "Range", wanted).expect(416, "InvalidRange"); refused.element("ActualObjectSize") != "10" {
			t.Errorf("incomplete error %s", refused.body)
		}
	}

	day := 24 * time.Hour
	before, after := time.Now().Add(-day).UTC().Format(http.TimeFormat), time.Now().Add(day).UTC().Format(http.TimeFormat)
	for _, one := range []struct {
		status  int
		headers []string
	}{
		{200, []string{"If-Match", etag}}, {200, []string{"If-Match", strings.Trim(etag, `"`)}}, {200, []string{"If-Match", "*"}},
		{412, []string{"If-Match", `"other"`}}, {304, []string{"If-None-Match", etag}}, {304, []string{"If-None-Match", `"other", ` + etag}},
		{200, []string{"If-None-Match", `"other"`}}, {200, []string{"If-Modified-Since", before}}, {304, []string{"If-Modified-Since", modified}},
		{200, []string{"If-Modified-Since", after}}, {200, []string{"If-Unmodified-Since", modified}}, {412, []string{"If-Unmodified-Since", before}},
		{200, []string{"If-Match", etag, "If-Unmodified-Since", before}}, {200, []string{"If-None-Match", `"other"`, "If-Modified-Since", modified}},
	} {
		code := ""
		if one.status == 412 {
			code = "PreconditionFailed"
		}
		read := c.do("GET", "/bucket/key", "", one.headers...).expect(one.status, code)
		if one.status == 304 {
			read.expectBody("").expectHeaders("ETag", etag)
		}
	}
}

func TestConditionalWrites(t *testing.T) {
	c := newBucket(t)
	c.do("PUT", "/bucket/key", "", "If-Match", `"other"`).expect(404, "NoSuchKey")
	etag := c.do("PUT", "/bucket/key", "one", "If-None-Match", "*").expect(200, "").header.Get("ETag")
	if refused := c.do("PUT", "/bucket/key", "two", "If-None-Match", "*").expect(412, "PreconditionFailed"); refused.element("Condition") != "If-None-Match" {
		t.Errorf("incomplete error %s", refused.body)
	}
	c.do("PUT", "/bucket/key", "two", "If-Match", `"other"`).expect(412, "PreconditionFailed")
	c.do("PUT", "/bucket/key", "two", "If-None-Match", etag).expect(501, "NotImplemented")
	c.do("PUT", "/bucket/key", "two", "If-Match", "*").expect(501, "NotImplemented")
	c.do("PUT", "/bucket/key", "two", "If-Match", etag, "If-None-Match", "*").expect(501, "NotImplemented")
	c.do("PUT", "/bucket/key", "", copySource, "/bucket/key", metadataDirective, "REPLACE", "If-None-Match", "*").expect(412, "PreconditionFailed")
	c.do("PUT", "/bucket/key", "two", "If-Match", etag).expect(200, "")
	c.do("DELETE", "/bucket/key", "", "If-Match", etag).expect(412, "PreconditionFailed")
	c.do("DELETE", "/bucket/key", "", "x-amz-if-match-size", "3").expect(501, "NotImplemented")
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody("two")

	// Of many writers with the same condition, one wins.
	race := func(key string, headers ...string) {
		var won atomic.Int32
		var writers sync.WaitGroup
		for i := range 20 {
			writers.Go(func() {
				if c.do("PUT", key, fmt.Sprint(i), headers...).status == 200 {
					won.Add(1)
				}
			})
		}
		if writers.Wait(); won.Load() != 1 {
			t.Errorf("%d writers with %v won", won.Load(), headers)
		}
	}
	race("/bucket/new", "If-None-Match", "*")
	race("/bucket/key", "If-Match", c.do("HEAD", "/bucket/key", "").header.Get("ETag"))
}

func TestCopies(t *testing.T) {
	c := newBucket(t)
	c.do("PUT", "/other", "").expect(200, "")
	etag := c.do("PUT", "/bucket/a%20b%3F", "body", "Content-Type", "text/plain", "x-amz-meta-color", "blue", "x-amz-storage-class", "STANDARD_IA").expect(200, "").header.Get("ETag")
	source := []string{copySource, "bucket/a%20b%3F"}
	with := func(headers ...string) []string { return append(headers, source...) }

	copied := c.do("PUT", "/other/copy", "", with("Content-Type", "ignored", "x-amz-meta-color", "ignored")...).expect(200, "")
	if copied.element("ETag") != etag || copied.element("LastModified") == "" || copied.element("ChecksumCRC64NVME") == "" {
		t.Errorf("incomplete answer %s", copied.body)
	}
	c.do("GET", "/other/copy", "").expectBody("body").expectHeaders("Content-Type", "text/plain", "x-amz-meta-color", "blue", "x-amz-storage-class", "")
	c.do("PUT", "/other/copy", "", with(metadataDirective, "REPLACE", "x-amz-meta-size", "small", checksumChoice, "SHA1")...).expect(200, "")
	c.do("GET", "/other/copy", "", "x-amz-checksum-mode", "ENABLED").expectBody("body").expectHeaders("Content-Type", "binary/octet-stream",
		"x-amz-meta-color", "", "x-amz-meta-size", "small", "x-amz-checksum-sha1", "Agg/RXngimEkJcDBoX7ket14O5Q=")

	c.do("PUT", "/bucket/a%20b%3F", "", source...).expect(400, "InvalidRequest")
	c.do("PUT", "/bucket/a%20b%3F", "", with(metadataDirective, "REPLACE", "x-amz-meta-color", "red")...).expect(200, "")
	c.do("GET", "/bucket/a%20b%3F", "").expectBody("body").expectHeaders("x-amz-meta-color", "red")
	c.do("PUT", "/other/copy", "", copySource, "bucket/a+b%3F").expect(200, "") // A plus sign stands for a space here.
	for _, one := range []struct {
		status        int
		code, source  string
		header, value string
	}{
		{404, "NoSuchBucket", "missing/key", "", ""}, {404, "NoSuchKey", "bucket/missing", "", ""}, {400, "InvalidArgument", "bucket", "", ""},
		{412, "PreconditionFailed", source[1], "if-match", "other"}, {200, "", source[1], "if-match", etag},
		{412, "PreconditionFailed", source[1], "if-none-match", etag}, {200, "", source[1], "if-none-match", "other"},
	} {
		c.do("PUT", "/other/key", "", copySource, one.source, sourcePrefix+one.header, one.value).expect(one.status, one.code)
	}
}

func TestDeletes(t *testing.T) {
	c := newBucket(t)
	remove := func(document string, headers ...string) *answer {
		return c.do("POST", "/bucket?delete", document, append(headers, "x-amz-sdk-checksum-algorithm", "SHA256", "x-amz-checksum-sha256", base64Sum(document))...)
	}
	key := func(name string) string { return "<Object><Key>" + name + "</Key></Object>" }
	for _, name := range []string{"a", "b", "c&d", "%01"} {
		c.do("PUT", "/bucket/"+name, "").expect(200, "")
	}
	c.do("DELETE", "/bucket/missing", "").expect(204, "").expectBody("")
	answer := remove("<Delete>"+key("a")+key("c&amp;d")+key("missing")+"<Object><Key>b</Key><VersionId>old</VersionId></Object></Delete>").expect(200, "NoSuchVersion")
	if keys := answer.element("Key"); keys != "a,c&d,missing,b" {
		t.Errorf("the answer names the keys %s", keys)
	}
	if quiet := remove("<Delete><Quiet>true</Quiet>"+key("b")+"</Delete>").expect(200, ""); quiet.element("Key") != "" {
		t.Errorf("a quiet delete names %s", quiet.body)
	}
	if left := c.do("GET", "/bucket?encoding-type=url", "").element("Key"); left != "%01" {
		t.Errorf("the keys %s are left", left)
	}
	remove("<Delete>"+strings.Repeat(key("a"), 1001)+"</Delete>").expect(400, "MalformedXML")
	remove("<Delete></Delete>").expect(400, "MalformedXML")
	remove("<Delete>").expect(400, "MalformedXML")
	c.do("POST", "/bucket?delete", "<Delete>"+key("a")+"</Delete>").expect(400, "InvalidRequest")
	c.do("GET", "/bucket/a?versionId=old", "").expect(400, "InvalidArgument")
	c.do("GET", "/bucket/%01?versionId=null", "").expect(200, "")
}

func TestACLs(t *testing.T) {
	c := newBucket(t)
	grants := func(target string) string {
		read := c.do("GET", target+"?acl", "").expect(200, "")
		return read.element("Permission") + " " + read.element("URI")
	}
	if found := grants("/bucket"); found != "FULL_CONTROL " {
		t.Errorf("a new bucket grants %s", found)
	}
	const public = "FULL_CONTROL,READ " + allUsers
	c.do("PUT", "/bucket/key", "body", "x-amz-acl", "public-read").expect(200, "")
	if found := grants("/bucket/key"); found != public {
		t.Errorf("a public object grants %s", found)
	}
	c.do("PUT", "/bucket?acl", "", "x-amz-acl", "public-read").expect(200, "")
	document := c.do("GET", "/bucket?acl", "").body
	c.do("PUT", "/bucket/key?acl", "", "x-amz-grant-read", `uri="`+logDelivery+`"`).expect(200, "")
	if found := grants("/bucket/key"); found != "READ "+logDelivery {
		t.Errorf("the object grants %s", found)
	}
	c.do("PUT", "/bucket/key?acl", document).expect(200, "")
	if found := grants("/bucket/key"); found != public {
		t.Errorf("the object grants %s", found)
	}
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody("body")
	c.do("PUT", "/bucket/key", "", "x-amz-acl", "nobody").expect(400, "InvalidArgument")
	c.do("PUT", "/bucket/key", "", "x-amz-grant-read", `uri="http://nobody"`).expect(400, "InvalidArgument")
	c.do("PUT", "/bucket/key", "", "x-amz-acl", "private", "x-amz-grant-read", "id="+owner).expect(400, "InvalidRequest")
	c.do("PUT", "/bucket/key?acl", "").expect(400, "MissingSecurityHeader")
	c.do("PUT", "/bucket/key?acl", "<AccessControlPolicy></AccessControlPolicy>").expect(400, "MalformedACLError")
}
