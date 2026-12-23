package s3

import (
	"fmt"
	"strings"
	"testing"
)

// tagDocument takes keys and values in turn.
func tagDocument(tags ...string) string {
	var document strings.Builder
	for i := 0; i < len(tags); i += 2 {
		fmt.Fprintf(&document, "<Tag><Key>%s</Key><Value>%s</Value></Tag>", tags[i], tags[i+1])
	}
	return "<Tagging><TagSet>" + document.String() + "</TagSet></Tagging>"
}

func manyTags(count int) (tags []string) {
	for i := range count {
		tags = append(tags, fmt.Sprint("key", i), "value")
	}
	return tags
}

// expectTags compares the tags of an object or a bucket with keys and values in turn.
func (c *client) expectTags(target string, tags ...string) {
	c.t.Helper()
	read := c.do("GET", target, "").expect(200, "")
	var found []string
	values := read.elements("Value")
	for i, key := range read.elements("Key") {
		found = append(found, key, values[i])
	}
	if strings.Join(found, " ") != strings.Join(tags, " ") {
		c.t.Errorf("%s has the tags %q, expected %q", target, found, tags)
	}
}

func TestObjectTags(t *testing.T) {
	c := newBucket(t)
	c.put("/bucket/key", "body", tagging, "color=dark%20blue&&empty&a%3Ab=x%2By")
	c.expectTags("/bucket/key?tagging", "a:b", "x+y", "color", "dark blue", "empty", "")
	for _, method := range []string{"GET", "HEAD"} {
		c.do(method, "/bucket/key", "").expect(200, "").expectHeaders("x-amz-tagging-count", "3")
	}
	c.do("PUT", "/bucket/key?tagging", tagDocument("size", "small")).expect(200, "")
	c.expectTags("/bucket/key?tagging", "size", "small")

	c.put("/bucket/copy", "", copySource, "bucket/key", tagging, "ignored=yes")
	c.expectTags("/bucket/copy?tagging", "size", "small")
	c.put("/bucket/copy", "", copySource, "bucket/key", taggingDirective, "REPLACE", tagging, "size=large")
	c.expectTags("/bucket/copy?tagging", "size", "large")
	c.put("/bucket/copy", "", copySource, "bucket/key", taggingDirective, "REPLACE")
	c.expectTags("/bucket/copy?tagging")
	c.do("PUT", "/bucket/copy", "", copySource, "bucket/key", taggingDirective, "MERGE").expect(400, "InvalidArgument")

	c.do("DELETE", "/bucket/key?tagging", "").expect(204, "")
	c.expectTags("/bucket/key?tagging")
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody("body").expectHeaders("x-amz-tagging-count", "")
	c.put("/bucket/key", "body", tagging, "a=b")
	c.put("/bucket/key", "body")
	c.expectTags("/bucket/key?tagging") // An overwrite does not keep them.

	if missing := c.do("GET", "/bucket/missing?tagging", "").expect(404, "NoSuchKey"); missing.element("Key") != "bucket/missing" {
		t.Errorf("the error names the key %s", missing.element("Key"))
	}
	c.do("PUT", "/bucket/missing?tagging", tagDocument("a", "b")).expect(404, "NoSuchKey")
	c.do("DELETE", "/bucket/missing?tagging", "").expect(404, "NoSuchKey")
}

func TestTagsOfVersions(t *testing.T) {
	c := newBucket(t)
	c.setVersioning("Enabled")
	one, two := c.put("/bucket/key", "one", tagging, "n=1"), c.put("/bucket/key", "two", tagging, "n=2")
	c.do("PUT", "/bucket/key?tagging&versionId="+one, tagDocument("n", "one")).expect(200, "").expectHeaders(versionID, one)
	c.expectTags("/bucket/key?tagging&versionId="+one, "n", "one")
	c.expectTags("/bucket/key?tagging", "n", "2")
	c.do("DELETE", "/bucket/key?tagging&versionId="+one, "").expect(204, "").expectHeaders(versionID, one)
	c.expectTags("/bucket/key?tagging&versionId=" + one)
	c.expectTags("/bucket/key?tagging&versionId="+two, "n", "2")
	c.do("GET", "/bucket/key?versionId="+one, "").expect(200, "").expectBody("one")

	c.do("PUT", "/bucket/key?tagging&versionId=made-up", tagDocument("n", "3")).expect(400, "InvalidArgument")
	marker := c.do("DELETE", "/bucket/key", "").header.Get(versionID)
	for _, target := range []string{"/bucket/key?tagging", "/bucket/key?tagging&versionId=" + marker} {
		c.do("GET", target, "").expect(405, "MethodNotAllowed").expectHeaders(versionID, marker, deleteMarker, "true")
		c.do("PUT", target, tagDocument("n", "3")).expect(405, "MethodNotAllowed")
		c.do("DELETE", target, "").expect(405, "MethodNotAllowed")
	}
}

// What S3 refuses in the tags of an object, of a bucket and in the header leaves the old tags.
func TestTagLimits(t *testing.T) {
	c := newBucket(t)
	c.put("/bucket/key", "body", tagging, "kept=yes")
	c.do("PUT", "/bucket?tagging", tagDocument("kept", "yes")).expect(204, "")
	long := strings.Repeat("ü", maxTagKey)
	for _, one := range []struct{ code, message, document string }{
		{"InvalidTag", "TagKey", tagDocument(long+"x", "")},
		{"InvalidTag", "TagValue", tagDocument("key", long+long+"x")},
		{"InvalidTag", "TagKey", tagDocument("", "value")},
		{"InvalidTag", "TagKey", tagDocument("a#b", "value")},
		{"InvalidTag", "TagValue", tagDocument("key", "a,b")},
		{"InvalidTag", "same key", tagDocument("key", "1", "key", "2")},
		{"InvalidTag", "aws:owner", tagDocument("aws:owner", "me")},
		{"BadRequest", "greater than", tagDocument(manyTags(51)...)},
		{"MalformedXML", "", "<Tagging><TagSet><Tag><Key>a</Key></Tag></TagSet></Tagging>"},
		{"MalformedXML", "", "<Tagging><TagSet><Tag><Key>a</Key><Value>b</Value><Note>c</Note></Tag></TagSet></Tagging>"},
		{"MalformedXML", "", "<Tagging><Tags></Tags></Tagging>"},
		{"MalformedXML", "", "<Tags></Tags>"},
		{"MissingRequestBodyError", "", ""},
	} {
		for _, target := range []string{"/bucket/key?tagging", "/bucket?tagging"} {
			if refused := c.do("PUT", target, one.document).expect(400, one.code); !strings.Contains(refused.body, one.message) {
				t.Errorf("%q is missing in %s", one.message, refused.body)
			}
			c.expectTags(target, "kept", "yes")
		}
	}
	for _, header := range []string{"a=1&a=2", "a=1,b=2", "a=%ZZ", "=", "=b", "a=%FF"} {
		c.do("PUT", "/bucket/key", "new", tagging, header).expect(400, "InvalidArgument")
	}
	c.do("PUT", "/bucket/key", "new", tagging, "aws%3Aowner=me").expect(400, "InvalidTag")
	c.do("PUT", "/bucket/key", "new", tagging, "a&b&c&d&e&f&g&h&i&j&k").expect(400, "BadRequest")
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody("body")

	c.do("PUT", "/bucket/key?tagging", tagDocument(manyTags(10)...)).expect(200, "")
	c.do("PUT", "/bucket/key?tagging", tagDocument(manyTags(11)...)).expect(400, "BadRequest")
	c.do("PUT", "/bucket?tagging", tagDocument(manyTags(50)...)).expect(204, "")
	c.do("PUT", "/bucket/key?tagging", tagDocument(long, long+long)).expect(200, "")
	c.expectTags("/bucket/key?tagging", long, long+long)
}

// S3 reads the document in a form less strictly than one in a request.
func TestTagsInForms(t *testing.T) {
	c := newBucket(t)
	c.do("PUT", "/bucket?acl", "", "x-amz-acl", "public-read-write").expect(200, "")
	upload := func(document string) *answer { return c.upload("key", "key", "tagging", document, "file", "body") }
	upload(tagDocument("size", "small", "color", "")).expect(204, "")
	c.expectTags("/bucket/key?tagging", "color", "", "size", "small")
	upload("not XML").expect(400, "MalformedXML")
	upload(tagDocument("aws:owner", "me")).expect(400, "InvalidTag")
	upload(tagDocument(manyTags(11)...)).expect(400, "BadRequest")
	c.expectTags("/bucket/key?tagging", "color", "", "size", "small")
	upload("<Other></Other>").expect(204, "")
	c.expectTags("/bucket/key?tagging")
}

func TestBucketTags(t *testing.T) {
	c := newBucket(t)
	c.do("GET", "/bucket?tagging", "").expect(404, "NoSuchTagSet")
	c.do("PUT", "/bucket?tagging", tagDocument("team", "a", "stage", "")).expect(204, "")
	c.expectTags("/bucket?tagging", "stage", "", "team", "a")
	c.do("PUT", "/bucket?tagging", tagDocument()).expect(204, "")
	c.do("GET", "/bucket?tagging", "").expect(404, "NoSuchTagSet")
	c.do("PUT", "/bucket?tagging", tagDocument("team", "b")).expect(204, "")
	for range 2 {
		c.do("DELETE", "/bucket?tagging", "").expect(204, "")
	}
	c.do("GET", "/bucket?tagging", "").expect(404, "NoSuchTagSet")
	c.do("GET", "/missing?tagging", "").expect(404, "NoSuchBucket")
}

func TestTagsOfNewBuckets(t *testing.T) {
	c := newClient(t)
	document := func(tags string) string {
		return "<CreateBucketConfiguration><Tags>" + tags + "</Tags></CreateBucketConfiguration>"
	}
	with := func(tags ...string) string {
		inner := strings.TrimPrefix(tagDocument(tags...), "<Tagging><TagSet>")
		return document(strings.TrimSuffix(inner, "</TagSet></Tagging>"))
	}
	for _, refused := range []struct {
		status         int
		code, document string
	}{
		{400, "MalformedXML", document("<Tag><Value>a</Value></Tag>")},
		{400, "MalformedXML", document("<Tag><Key>a</Key></Tag>")},
		{400, "MalformedXML", document("<Tag><Key>a</Key><Value>a</Value><Color/></Tag>")},
		{400, "MalformedXML", document("</Tags><Tags>")},
		{400, "InvalidTag", with("aws:a", "a")},
		{400, "InvalidTag", with("a,b", "a")},
		{400, "InvalidTag", with("a", "a,b")},
		{400, "BadRequest", with(manyTags(51)...)},
		{400, "InvalidLocationConstraint", strings.Replace(with("a", "b"), "<Tags>", "<LocationConstraint>eu-west-1</LocationConstraint><Tags>", 1)},
		{500, "InternalError", with("a", "b", "a", "c")},
		{501, "NotImplemented", "<CreateBucketConfiguration><Bucket><Type>Directory</Type></Bucket></CreateBucketConfiguration>"},
	} {
		c.do("PUT", "/tagged", refused.document).expect(refused.status, refused.code)
	}
	c.do("HEAD", "/tagged", "").expect(404, "")

	c.do("PUT", "/tagged", with("team", "a", "env", "")).expect(200, "")
	c.expectTags("/tagged?tagging", "env", "", "team", "a")
	c.do("PUT", "/tagged", with("team", "a", "env", "")).expect(409, "BucketAlreadyOwnedByYou")
	c.do("PUT", "/tagged", document("")).expect(200, "")
	c.do("PUT", "/tagged", "").expect(200, "")
	c.expectTags("/tagged?tagging", "env", "", "team", "a")
	c.do("PUT", "/untagged", document("")).expect(200, "")
	c.do("GET", "/untagged?tagging", "").expect(404, "NoSuchTagSet")
}
