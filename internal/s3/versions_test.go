package s3

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

const versionsQuery = "/bucket?versions"

func (c *client) setVersioning(status string) {
	c.t.Helper()
	c.do("PUT", "/bucket?versioning", "<VersioningConfiguration><Status>"+status+"</Status></VersioningConfiguration>").expect(200, "")
}

// put writes an object and returns its version id, which is empty when the answer names none.
func (c *client) put(target, body string, headers ...string) string {
	c.t.Helper()
	return c.do("PUT", target, body, headers...).expect(200, "").header.Get(versionID)
}

// deleteAll expects the error codes of single keys, which come in an answer with the status 200.
func (c *client) deleteAll(document, codes string) *answer {
	c.t.Helper()
	document = "<Delete>" + document + "</Delete>"
	return c.do("POST", "/bucket?delete", document, "x-amz-checksum-sha256", base64Sum(document)).expect(200, codes)
}

func listedKey(key, version string) string {
	return "<Object><Key>" + key + "</Key><VersionId>" + version + "</VersionId></Object>"
}

func TestVersioningState(t *testing.T) {
	c := newBucket(t)
	state := func() string { return c.do("GET", "/bucket?versioning", "").expect(200, "").element("Status") }
	set := func(content string) *answer {
		return c.do("PUT", "/bucket?versioning", "<VersioningConfiguration>"+content+"</VersioningConfiguration>")
	}
	if found := state(); found != "" {
		t.Errorf("a new bucket has the state %s", found)
	}
	set("<Status>Enabled</Status>").expect(200, "")
	set("<Status>Suspended</Status><MfaDelete>Disabled</MfaDelete>").expect(200, "")
	set("<Status>enabled</Status>").expect(400, "MalformedXML")
	set("<Status>Disabled</Status>").expect(400, "MalformedXML")
	set("<Status>Enabled</Status><MfaDelete>Off</MfaDelete>").expect(400, "MalformedXML")
	set("").expect(400, "IllegalVersioningConfigurationException")
	c.do("PUT", "/bucket?versioning", "").expect(400, "MissingRequestBodyError")
	// Nobody has a device here, and a request that says otherwise is refused by the name of the header.
	set("<Status>Enabled</Status><MfaDelete>Enabled</MfaDelete>").expect(403, "AccessDenied")
	c.do("DELETE", "/bucket/key", "", "x-amz-mfa", "device 123456").expect(501, "NotImplemented")
	if found := state(); found != "Suspended" {
		t.Errorf("the refused requests left the state %s", found)
	}
	c.do("GET", "/missing?versioning", "").expect(404, "NoSuchBucket")
}

// A key goes through a bucket without versions, with versions, and with versions suspended.
func TestVersions(t *testing.T) {
	c := newBucket(t)
	if id := c.put("/bucket/key", "zero"); id != "" {
		t.Errorf("a bucket without versions gave the id %s", id)
	}
	c.do("GET", "/bucket/key?versionId=null", "").expect(200, "").expectBody("zero").expectHeaders(versionID, "")

	c.setVersioning("Enabled")
	c.do("HEAD", "/bucket/key", "").expect(200, "").expectHeaders(versionID, nullVersion)
	one, two := c.put("/bucket/key", "one"), c.put("/bucket/key", "two")
	if len(one) != 32 || len(two) != 32 || one == two {
		t.Fatalf("the ids are %q and %q", one, two)
	}
	for version, body := range map[string]string{nullVersion: "zero", one: "one", two: "two"} {
		c.do("GET", "/bucket/key?versionId="+version, "").expect(200, "").expectBody(body).expectHeaders(versionID, version)
	}
	c.do("GET", "/bucket/key", "", "Range", "bytes=0-1").expect(206, "").expectBody("tw").expectHeaders(versionID, two)
	c.do("GET", "/bucket/key", "", "If-None-Match", "*").expect(304, "").expectHeaders(versionID, two)
	c.do("GET", "/bucket/key", "", "If-Match", "other").expect(412, "PreconditionFailed").expectHeaders(versionID, "")

	marker := c.do("DELETE", "/bucket/key", "").expect(204, "").expectHeaders(deleteMarker, "true").header.Get(versionID)
	hidden := []string{versionID, marker, deleteMarker, "true"}
	c.do("GET", "/bucket/key", "").expect(404, "NoSuchKey").expectHeaders(hidden...)
	c.do("HEAD", "/bucket/key", "").expect(404, "").expectHeaders(hidden...)
	c.do("GET", "/bucket/key?acl", "").expect(404, "NoSuchKey").expectHeaders(hidden...)
	if refused := c.do("GET", "/bucket/key?versionId="+marker, "").expect(405, "MethodNotAllowed").expectHeaders(hidden...); refused.element("ResourceType") != "DeleteMarker" || refused.header.Get("Allow") != "DELETE" {
		t.Errorf("incomplete error %s", refused.body)
	}
	c.do("GET", "/bucket/key?acl&versionId="+marker, "").expect(405, "MethodNotAllowed")
	c.do("PUT", "/bucket/key?acl", "", "x-amz-acl", "private").expect(405, "MethodNotAllowed")
	c.do("PUT", "/bucket/key?acl&versionId="+one, "", "x-amz-acl", "public-read").expect(200, "").expectHeaders(versionID, one)
	if acl := c.do("GET", "/bucket/key?acl&versionId="+two, "").expect(200, "").expectHeaders(versionID, two); acl.element("Permission") != fullControl {
		t.Errorf("the ACL of one version changed another: %s", acl.body)
	}

	// The deletion of the marker brings the key back.
	c.do("DELETE", "/bucket/key?versionId="+marker, "").expect(204, "").expectHeaders(hidden...)
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody("two")
	c.do("DELETE", "/bucket/key?versionId="+two, "").expect(204, "").expectHeaders(versionID, two, deleteMarker, "")
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody("one")

	c.setVersioning("Suspended")
	if id := c.put("/bucket/key", "three"); id != "" {
		t.Errorf("a suspended bucket gave the id %s", id)
	}
	c.do("GET", "/bucket/key?versionId=null", "").expect(200, "").expectBody("three").expectHeaders(versionID, nullVersion)
	c.do("GET", "/bucket/key?versionId="+one, "").expect(200, "").expectBody("one")
	c.do("DELETE", "/bucket/key", "").expect(204, "").expectHeaders(versionID, nullVersion, deleteMarker, "true")
	c.do("GET", "/bucket/key?versionId=null", "").expect(405, "MethodNotAllowed")
	listing := c.do("GET", versionsQuery, "").expect(200, "")
	if ids := listing.elements("VersionId"); !slices.Equal(ids, []string{nullVersion, one}) {
		t.Errorf("the versions %q are left", ids)
	}

	if refused := c.do("DELETE", "/bucket", "").expect(409, "BucketNotEmpty"); !strings.Contains(refused.body, "all versions") {
		t.Errorf("unexpected error %s", refused.body)
	}
	c.do("DELETE", "/bucket/key?versionId="+one, "").expect(204, "")
	c.do("DELETE", "/bucket", "").expect(409, "BucketNotEmpty")
	c.do("DELETE", "/bucket/key?versionId=null", "").expect(204, "").expectHeaders(deleteMarker, "true")
	c.do("DELETE", "/bucket", "").expect(204, "")
}

func TestVersionIDs(t *testing.T) {
	c := newBucket(t)
	c.setVersioning("Enabled")
	id := c.put("/bucket/key", "body")
	other := c.put("/bucket/other", "body")
	for _, malformed := range []string{"abc", strings.Repeat("A", 32), id + "A", id[:28] + "ABCD", strings.Repeat("%21", 32)} {
		for _, method := range []string{"GET", "DELETE"} {
			c.do(method, "/bucket/key?versionId="+malformed, "").expect(400, "InvalidArgument")
		}
		c.do("PUT", "/bucket/copy", "", copySource, "bucket/missing?versionId="+malformed).expect(400, "InvalidRequest")
		c.do("GET", versionsQuery+"&key-marker=key&version-id-marker="+malformed, "").expect(400, "InvalidArgument")
		c.do("GET", "/bucket/key?acl&versionId="+malformed, "").expect(400, "InvalidArgument")
	}
	c.do("GET", "/bucket/key?versionId=", "").expect(400, "InvalidArgument")
	for _, unknown := range []string{other, nullVersion} {
		c.do("GET", "/bucket/key?versionId="+unknown, "").expect(404, "NoSuchVersion").expectHeaders(versionID, "")
		c.do("PUT", "/bucket/copy", "", copySource, "bucket/key?versionId="+unknown).expect(404, "NoSuchVersion")
		c.do("DELETE", "/bucket/key?versionId="+unknown, "").expect(204, "")
	}
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody("body")
	c.do("GET", "/bucket/other", "").expect(200, "").expectBody("body")
}

func TestDeleteManyVersions(t *testing.T) {
	c := newBucket(t)
	c.setVersioning("Enabled")
	one, two := c.put("/bucket/key", "one"), c.put("/bucket/key", "two")
	hidden := c.deleteAll("<Object><Key>key</Key></Object><Object><Key>never</Key></Object>", "")
	markers := hidden.elements("DeleteMarkerVersionId")
	if len(markers) != 2 || hidden.element("DeleteMarker") != "true,true" || hidden.element("VersionId") != "" {
		t.Fatalf("incomplete answer %s", hidden.body)
	}
	left := c.deleteAll(listedKey("key", markers[0])+listedKey("key", two)+listedKey("key", "made-up")+
		"<Object><Key>key</Key><VersionId>"+one+"</VersionId><ETag>*</ETag></Object>", "NoSuchVersion,NotImplemented")
	if left.element("DeleteMarkerVersionId") != markers[0] {
		t.Errorf("unexpected answer %s", left.body)
	}
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody("one")
	again := c.deleteAll(listedKey("key", two)+listedKey("never", markers[1])+listedKey("key", one), "")
	if len(again.elements("Deleted")) != 3 {
		t.Errorf("unexpected answer %s", again.body)
	}
	c.do("DELETE", "/bucket", "").expect(204, "")
}

// A public bucket takes versions and delete markers from everyone, but only its owner removes them.
func TestAnonymousVersions(t *testing.T) {
	c := newBucket(t)
	c.setVersioning("Enabled")
	c.do("PUT", "/bucket?acl", "", "x-amz-acl", "public-read-write").expect(200, "")
	anonymous := func(method, target, body string) *answer { return c.send(c.request(method, target, body)) }
	one := c.upload("key", "key", "file", "one").expect(204, "").header.Get(versionID)
	two := anonymous("PUT", "/bucket/key", "two").expect(200, "").header.Get(versionID)
	marker := anonymous("DELETE", "/bucket/key", "").expect(204, "").expectHeaders(deleteMarker, "true").header.Get(versionID)
	anonymous("DELETE", "/bucket/key?versionId="+two, "").expect(403, "AccessDenied")
	document := "<Delete>" + listedKey("key", one) + "</Delete>"
	c.send(c.request("POST", "/bucket?delete", document, "x-amz-checksum-sha256", base64Sum(document))).expect(200, "AccessDenied")
	if ids := anonymous("GET", versionsQuery, "").expect(200, "").elements("VersionId"); !slices.Equal(ids, []string{marker, two, one}) {
		t.Errorf("the versions %q are left", ids)
	}
}

func TestCopiesOfVersions(t *testing.T) {
	c := newBucket(t)
	c.do("PUT", "/plain", "").expect(200, "")
	c.setVersioning("Enabled")
	one := c.put("/bucket/key", "one")
	c.put("/bucket/key", "two")
	copied := c.do("PUT", "/bucket/copy", "", copySource, "bucket/key?versionId="+one).expect(200, "").expectHeaders("x-amz-copy-source-version-id", one)
	c.do("GET", "/bucket/copy?versionId="+copied.header.Get(versionID), "").expect(200, "").expectBody("one")
	c.do("PUT", "/plain/copy", "", copySource, "bucket/key?versionId="+one).expect(200, "").expectHeaders(versionID, "")
	// A copy of an old version onto its own key restores it.
	c.do("PUT", "/bucket/key", "", copySource, "bucket/key?versionId="+one).expect(200, "")
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody("one")

	marker := c.do("DELETE", "/bucket/key", "").header.Get(versionID)
	c.do("PUT", "/bucket/copy", "", copySource, "bucket/key").expect(404, "NoSuchKey").expectHeaders(versionID, marker, deleteMarker, "true")
	c.do("PUT", "/bucket/copy", "", copySource, "bucket/key?versionId="+marker).expect(400, "InvalidRequest")
	c.setVersioning("Suspended")
	c.do("PUT", "/bucket/copy", "", copySource, "plain/copy").expect(200, "").expectHeaders(versionID, nullVersion, "x-amz-copy-source-version-id", "")
}

// A condition looks only at the current version, and a delete marker counts as no object.
func TestConditionsOnVersions(t *testing.T) {
	c := newBucket(t)
	c.setVersioning("Enabled")
	one := c.do("PUT", "/bucket/key", "one").header.Get("ETag")
	two := c.do("PUT", "/bucket/key", "two").header.Get("ETag")
	c.do("PUT", "/bucket/key", "three", "If-Match", one).expect(412, "PreconditionFailed")
	c.do("PUT", "/bucket/key", "three", "If-None-Match", "*").expect(412, "PreconditionFailed")
	c.do("DELETE", "/bucket/key", "", "If-Match", one).expect(412, "PreconditionFailed")
	c.do("DELETE", "/bucket/key", "", "If-Match", two).expect(204, "").expectHeaders(deleteMarker, "true")
	c.do("DELETE", "/bucket/key", "", "If-Match", "*").expect(404, "NoSuchKey")
	c.do("PUT", "/bucket/key", "three", "If-Match", two).expect(404, "NoSuchKey")
	c.do("PUT", "/bucket/key", "three", "If-None-Match", "*").expect(200, "")
	if ids := c.do("GET", versionsQuery, "").elements("VersionId"); len(ids) != 4 {
		t.Errorf("found %d versions after the refused requests, expected 4", len(ids))
	}
}

func TestListingVersions(t *testing.T) {
	c := newBucket(t)
	c.put("/bucket/a%20b", "null")
	c.setVersioning("Enabled")
	ids := map[string]string{"a b null": nullVersion}
	for _, name := range []string{"a b 1", "a b 2", "dir/x 1", "dir/y 1", "e 1"} {
		ids[name] = c.put("/bucket/"+strings.ReplaceAll(name[:len(name)-2], " ", "%20"), name)
	}
	ids["dir/y marker"] = c.do("DELETE", "/bucket/dir/y", "").header.Get(versionID)
	names := map[string]string{}
	for name, id := range ids {
		names[id] = name
	}
	// lines gives the versions by their names above, in the order of the document.
	lines := func(page *answer) []string {
		var found []string
		for _, id := range page.elements("VersionId") {
			found = append(found, names[id])
		}
		return append(found, page.elements("CommonPrefixes")...)
	}
	list := func(query string) *answer { return c.do("GET", versionsQuery+query, "").expect(200, "") }
	expect := func(query string, wanted ...string) *answer {
		t.Helper()
		page := list(query)
		if found := lines(page); !slices.Equal(found, wanted) {
			t.Errorf("%q lists %q, expected %q", query, found, wanted)
		}
		return page
	}

	all := []string{"a b 2", "a b 1", "a b null", "dir/x 1", "dir/y marker", "dir/y 1", "e 1"}
	page := expect("&encoding-type=url", all...)
	if latest := page.element("IsLatest"); latest != "true,false,false,true,true,false,true" {
		t.Errorf("IsLatest is %s", latest)
	}
	if keys := page.elements("Key"); keys[0] != "a+b" || len(page.elements("DeleteMarker")) != 1 || len(page.elements("ETag")) != 6 {
		t.Errorf("unexpected listing %s", page.body)
	}
	expect("&prefix=dir/", "dir/x 1", "dir/y marker", "dir/y 1")
	expect("&key-marker=a%20b", "dir/x 1", "dir/y marker", "dir/y 1", "e 1")
	expect("&key-marker=a%20b&version-id-marker=null", "dir/x 1", "dir/y marker", "dir/y 1", "e 1")
	expect("&key-marker=e&version-id-marker=null")
	if keys := list("&delimiter=/").elements("Prefix"); !slices.Equal(keys, []string{"", "dir/"}) {
		t.Errorf("found the prefixes %q", keys)
	}

	// Pages of every size give the same versions, also when the version in the marker is gone.
	for limit := 1; limit <= len(all); limit++ {
		var found []string
		for query, pages := "", 0; pages <= len(all); pages++ {
			page := list(fmt.Sprintf("&max-keys=%d%s", limit, query))
			found = append(found, lines(page)...)
			if page.element("IsTruncated") != "true" {
				break
			}
			query = "&key-marker=" + strings.ReplaceAll(page.element("NextKeyMarker"), " ", "%20") + "&version-id-marker=" + page.element("NextVersionIdMarker")
		}
		if !slices.Equal(found, all) {
			t.Errorf("pages of %d list %q", limit, found)
		}
	}
	grouped := list("&delimiter=/&max-keys=4")
	if grouped.element("NextKeyMarker") != "dir/" || grouped.element("NextVersionIdMarker") != "" {
		t.Errorf("a page that ends with a group goes on behind %s", grouped.body)
	}
	expect("&delimiter=/&key-marker=dir/", "e 1")
	c.do("DELETE", "/bucket/a%20b?versionId="+ids["a b 1"], "").expect(204, "")
	expect("&max-keys=1&key-marker=a%20b&version-id-marker="+ids["a b 1"], "a b null")

	c.do("GET", versionsQuery+"&version-id-marker="+ids["e 1"], "").expect(400, "InvalidArgument")
	c.do("GET", versionsQuery+"&key-marker=e&version-id-marker=", "").expect(400, "InvalidArgument")
	c.do("GET", versionsQuery+"&max-keys=-1", "").expect(400, "InvalidArgument")
	c.do("GET", versionsQuery, "", optionalAttributes, "Other").expect(400, "InvalidArgument")
	if keys := c.do("GET", "/bucket?list-type=2", "").element("Key"); keys != "a b,dir/x,e" {
		t.Errorf("the listing of objects shows %s", keys)
	}
}

// Every version keeps its file until it is removed, and then no file is left.
func TestFilesOfVersions(t *testing.T) {
	c := newBucket(t)
	large := strings.Repeat("0123456789", 200_000)
	c.put("/bucket/key", large)
	c.setVersioning("Enabled")
	one := c.put("/bucket/key", large)
	two := c.put("/bucket/key", large)
	c.expectFiles(3, "after three uploads")
	c.do("DELETE", "/bucket/key", "").expect(204, "")
	c.expectFiles(3, "behind a delete marker")
	c.do("DELETE", "/bucket/key?versionId="+one, "").expect(204, "")
	c.expectFiles(2, "after the deletion of a version")
	c.put("/bucket/copy", "", copySource, "bucket/key?versionId="+two)
	c.do("DELETE", "/bucket/key?versionId="+two, "").expect(204, "")
	c.expectFiles(2, "that a copy still needs")

	c.setVersioning("Suspended")
	c.put("/bucket/key", large) // takes the place of the first null version
	c.expectFiles(2, "after the null version was replaced")
	c.do("PUT", "/bucket/key", large, "If-Match", "other").expect(412, "PreconditionFailed")
	c.do("DELETE", "/bucket/key", "").expect(204, "") // The marker is the null version now.
	c.expectFiles(1, "under a delete marker that is the null version")
	listing := c.do("GET", versionsQuery, "").expect(200, "")
	var document strings.Builder
	for i, key := range listing.elements("Key") {
		document.WriteString(listedKey(key, listing.elements("VersionId")[i]))
	}
	c.deleteAll(document.String(), "")
	c.expectFiles(0, "after the deletion of every version")
	c.do("DELETE", "/bucket", "").expect(204, "")
}

// An upload has its place among the versions from its start, whenever it is complete.
func TestUploadsOfVersions(t *testing.T) {
	c := newBucket(t)
	c.setVersioning("Enabled")
	early := c.start("key", tagging, "sent=early")
	line := c.part("key", early, 1, "early")
	between := c.put("/bucket/key", "between")
	late := c.start("key")
	lateVersion := c.complete("key", late, c.part("key", late, 1, "late")).expect(200, "").header.Get(versionID)
	earlyVersion := c.complete("key", early, line).expect(200, "").header.Get(versionID)
	c.do("DELETE", "/bucket/key?uploadId="+early, "").expect(204, "").expectHeaders(versionID, earlyVersion)
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody("late").expectHeaders(versionID, lateVersion, "x-amz-tagging-count", "")
	if ids := c.do("GET", versionsQuery, "").elements("VersionId"); !slices.Equal(ids, []string{lateVersion, between, earlyVersion}) {
		t.Errorf("the versions %q are in the wrong order", ids)
	}

	c.do("GET", "/bucket/key?partNumber=1&versionId="+earlyVersion, "").expect(206, "").expectBody("early").
		expectHeaders(versionID, earlyVersion, "x-amz-tagging-count", "1", "x-amz-mp-parts-count", "1")
	c.expectTags("/bucket/key?tagging&versionId="+earlyVersion, "sent", "early")
	attributes := []string{wantedAttributes, "ObjectSize"}
	if size := c.do("GET", "/bucket/key?attributes&versionId="+between, "", attributes...).expect(200, "").expectHeaders(versionID, between).element("ObjectSize"); size != "7" {
		t.Errorf("the size is %s", size)
	}
	copied := c.start("copy")
	c.do("PUT", partOf("copy", copied, 1), "", copySource, "bucket/key?versionId="+between).expect(200, "").expectHeaders("x-amz-copy-source-version-id", between)

	marker := c.do("DELETE", "/bucket/key", "").header.Get(versionID)
	c.do("GET", "/bucket/key?attributes", "", attributes...).expect(404, "NoSuchKey").expectHeaders(versionID, marker)
	c.do("GET", "/bucket/key?attributes&versionId="+marker, "", attributes...).expect(405, "MethodNotAllowed")

	c.setVersioning("Suspended")
	for _, body := range []string{"null", "null again"} {
		id := c.start("key")
		c.complete("key", id, c.part("key", id, 1, body)).expect(200, "").expectHeaders(versionID, "")
		c.do("GET", "/bucket/key", "").expect(200, "").expectBody(body).expectHeaders(versionID, nullVersion)
	}
	if ids := c.do("GET", versionsQuery, "").elements("VersionId"); len(ids) != 5 {
		t.Errorf("found %d versions, expected 5", len(ids))
	}
}

// Writers and readers of one key never see a version of somebody else, and every write is kept.
func TestConcurrentVersions(t *testing.T) {
	c := newBucket(t)
	c.setVersioning("Enabled")
	var clients sync.WaitGroup
	for i := range 30 {
		clients.Go(func() {
			body := fmt.Sprint(i)
			id := c.do("PUT", "/bucket/key", body).header.Get(versionID)
			if read := c.do("GET", "/bucket/key?versionId="+id, ""); read.body != body {
				t.Errorf("the version of writer %s holds %q", body, read.body)
			}
			if i%3 == 0 {
				c.do("DELETE", "/bucket/key?versionId="+id, "")
			}
		})
	}
	clients.Wait()
	ids := c.do("GET", versionsQuery, "").elements("VersionId")
	if slices.Sort(ids); len(slices.Compact(ids)) != 20 {
		t.Errorf("%d versions are left, expected 20", len(ids))
	}
}
