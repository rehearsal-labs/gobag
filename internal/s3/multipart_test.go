package s3

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// first is the body of a part that may stand before others. It is large enough to be a file.
var first = strings.Repeat("0123456789abcdef", minPart/16)

func (c *client) start(key string, headers ...string) string {
	c.t.Helper()
	unescaped, _ := url.PathUnescape(key)
	started := c.do("POST", "/bucket/"+key+"?uploads", "", headers...).expect(200, "")
	if started.element("Bucket") != "bucket" || started.element("Key") != unescaped || started.element("UploadId") == "" {
		c.t.Fatalf("the upload started with %s", started.body)
	}
	return started.element("UploadId")
}

func partOf(key, id string, number any) string {
	return fmt.Sprintf("/bucket/%s?partNumber=%v&uploadId=%s", key, number, id)
}

// part uploads a part, and returns the line that names it in the request that completes the upload.
func (c *client) part(key, id string, number int, body string, headers ...string) string {
	c.t.Helper()
	kept := c.do("PUT", partOf(key, id, number), body, headers...).expect(200, "")
	line := fmt.Sprintf("<PartNumber>%d</PartNumber><ETag>%s</ETag>", number, kept.header.Get("ETag"))
	for _, one := range algorithms {
		if value := kept.header.Get(checksumHeader(one.name)); value != "" && len(headers) > 0 {
			line += "<Checksum" + one.name + ">" + value + "</Checksum" + one.name + ">"
		}
	}
	return "<Part>" + line + "</Part>"
}

func (c *client) complete(key, id string, lines string, headers ...string) *answer {
	c.t.Helper()
	return c.do("POST", "/bucket/"+key+"?uploadId="+id, "<CompleteMultipartUpload>"+lines+"</CompleteMultipartUpload>", headers...)
}

func (c *client) expectFiles(count int, when string) {
	c.t.Helper()
	// An answer can arrive before the server lets go of what it has sent.
	for deadline := time.Now().Add(5 * time.Second); c.files() != count; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			c.t.Fatalf("%d files are left %s, expected %d", c.files(), when, count)
		}
	}
}

func TestMultipartUpload(t *testing.T) {
	c := newBucket(t)
	given := []string{"Content-Type", "text/plain", "Cache-Control", "no-cache", "x-amz-meta-color", "blue", "x-amz-storage-class", "STANDARD_IA",
		"x-amz-website-redirect-location", "/other"}
	c.do("PUT", "/bucket/key", "before", "x-amz-meta-old", "1").expect(200, "")
	id := c.start("key", append(given, "x-amz-acl", "public-read")...)
	last := c.part("key", id, 7, "the end")
	c.part("key", id, 2, first)
	middle := c.part("key", id, 2, "x"+first)
	begin := c.part("key", id, 1, first)
	c.part("key", id, 9, first) // stays out of the object
	c.expectFiles(3, "before the upload is complete")
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody("before")

	done := c.complete("key", id, begin+middle+last).expect(200, "")
	etag := done.element("ETag")
	if !strings.HasSuffix(etag, `-3"`) || done.element("Location") != "http://"+c.address+"/bucket/key" || done.element("ChecksumType") != fullObject {
		t.Errorf("the upload ended with %s", done.body)
	}
	c.expectFiles(2, "of a finished object")
	whole := first + "x" + first + "the end"
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody(whole).expectHeaders(given...).expectHeaders("ETag", etag, "x-amz-meta-old", "", "x-amz-mp-parts-count", "")
	c.do("GET", "/bucket/key", "", "Range", fmt.Sprintf("bytes=%d-%d", minPart-2, minPart+2)).expect(206, "").expectBody("efx01")
	if acl := c.do("GET", "/bucket/key?acl", "").expect(200, "").body; !strings.Contains(acl, "AllUsers") {
		t.Errorf("the object has the ACL %s", acl)
	}
	// The ETag of a copy is that of one piece, and the copy keeps the content when the object goes.
	copied := c.do("PUT", "/bucket/copy", "", copySource, "/bucket/key").expect(200, "")
	if strings.Contains(copied.element("ETag"), "-") {
		t.Errorf("a copy has the ETag %s", copied.element("ETag"))
	}
	c.do("DELETE", "/bucket/key", "").expect(204, "")
	c.do("GET", "/bucket/copy", "").expect(200, "").expectBody(whole)
	c.do("DELETE", "/bucket/copy", "").expect(204, "")
	c.expectFiles(0, "without an object")

	// The upload has ended for good, and only an abort does not mind.
	c.complete("key", id, begin+middle+last).expect(404, "NoSuchUpload")
	c.do("PUT", partOf("key", id, 1), first).expect(404, "NoSuchUpload")
	c.do("GET", "/bucket/key?uploadId="+id, "").expect(404, "NoSuchUpload")
	c.do("DELETE", "/bucket/key?uploadId="+id, "").expect(204, "")
	c.do("GET", "/bucket/key", "").expect(404, "NoSuchKey")
	c.expectFiles(0, "after a refused part")
}

// The parts of an upload that never becomes an object must go with it.
func TestUnfinishedUploads(t *testing.T) {
	c := newBucket(t)
	id := c.start("key")
	line := c.part("key", id, 1, first)
	c.do("PUT", partOf("key", id, 1), first, "Content-MD5", "AAAAAAAAAAAAAAAAAAAAAA==").expect(400, "BadDigest")
	c.do("PUT", partOf("key", id, 1), first, "x-amz-checksum-crc32", "AAAAAA==").expect(400, "BadDigest")
	c.expectFiles(1, "after refused parts")
	c.complete("key", id, line+"<Part><PartNumber>2</PartNumber><ETag>x</ETag></Part>").expect(400, "InvalidPart")
	c.part("key", id, 1, "small") // takes the place of a file
	c.expectFiles(0, "after an overwrite")
	c.part("key", id, 1, first)
	c.do("DELETE", "/bucket/other?uploadId="+id, "").expect(404, "NoSuchUpload")
	c.do("DELETE", "/bucket/key?uploadId="+id, "").expect(204, "")
	c.do("DELETE", "/bucket/key?uploadId="+id, "").expect(204, "")
	c.do("DELETE", "/bucket/key?uploadId=other", "").expect(404, "NoSuchUpload")
	c.expectFiles(0, "after an abort")

	// A part that is still on its way when the upload ends.
	id = c.start("key")
	reader, writer := io.Pipe()
	request := c.request("PUT", partOf("key", id, 1), "", "X-Amz-Content-Sha256", unsigned)
	request.Body, request.ContentLength = reader, int64(len(first))
	sign(request, pair, defaultRegion, time.Now())
	late := make(chan *http.Response)
	go func() {
		response, _ := http.DefaultTransport.RoundTrip(request)
		late <- response
	}()
	io.WriteString(writer, first[1:])
	c.expectFiles(1, "of a part on its way")
	c.do("DELETE", "/bucket/key?uploadId="+id, "").expect(204, "")
	io.WriteString(writer, first[:1])
	if response := <-late; response == nil || response.StatusCode != 404 {
		t.Errorf("the late part gave %v", response)
	} else {
		response.Body.Close()
	}
	c.expectFiles(0, "after a late part")

	// An open upload does not keep a bucket, and its ID means nothing in the next one of the name.
	id = c.start("key")
	c.part("key", id, 1, first)
	c.do("DELETE", "/bucket", "").expect(204, "")
	c.expectFiles(0, "after the bucket")
	c.do("PUT", "/bucket", "").expect(200, "")
	c.do("PUT", partOf("key", id, 1), first).expect(404, "NoSuchUpload")
	c.do("DELETE", "/bucket/key?uploadId="+id, "").expect(404, "NoSuchUpload")

	id = c.start("key")
	c.server.Close()
	c.do("PUT", partOf("key", id, 1), first).expect(500, "InternalError")
	c.expectFiles(0, "of a closed server")
}

// Only one of two requests can complete an upload, and no reader sees anything but a whole object.
func TestUploadsAtTheSameTime(t *testing.T) {
	c := newBucket(t)
	for range 5 {
		id := c.start("key")
		line := c.part("key", id, 1, first) + c.part("key", id, 2, "end")
		var finished atomic.Int32
		var group sync.WaitGroup
		for range 4 {
			group.Go(func() {
				if c.complete("key", id, line).status == 200 {
					finished.Add(1)
				}
			})
			group.Go(func() { c.do("PUT", partOf("key", id, 1), first) })
			group.Go(func() {
				if read := c.do("GET", "/bucket/key", ""); read.status == 200 && read.body != first+"end" {
					t.Errorf("a read gave %d bytes", len(read.body))
				}
			})
		}
		if group.Wait(); finished.Load() != 1 {
			t.Errorf("%d requests completed the upload", finished.Load())
		}
	}
	c.do("DELETE", "/bucket/key", "").expect(204, "")
	c.expectFiles(0, "after five uploads")
}

func TestMultipartRefusals(t *testing.T) {
	c := newBucket(t)
	for _, one := range []struct {
		status  int
		code    string
		headers []string
	}{
		{400, "InvalidStorageClass", []string{"x-amz-storage-class", "FAST"}},
		{400, "InvalidRedirectLocation", []string{"x-amz-website-redirect-location", "other"}},
		{400, "InvalidRequest", []string{checksumChoice, "ADLER32"}},
		{400, "InvalidRequest", []string{checksumType, composite}},
		{400, "InvalidRequest", []string{checksumChoice, "CRC64NVME", checksumType, composite}},
		{400, "InvalidRequest", []string{checksumChoice, "SHA256", checksumType, fullObject}},
		{501, "NotImplemented", []string{checksumChoice, "XXHASH3"}},
		{501, "NotImplemented", []string{"x-amz-server-side-encryption", "AES256"}},
	} {
		c.do("POST", "/bucket/key?uploads", "", one.headers...).expect(one.status, one.code)
	}
	c.do("POST", "/missing/key?uploads", "").expect(404, "NoSuchBucket")

	id := c.start("key")
	for _, number := range []any{0, -1, 10001, "x", ""} {
		c.do("PUT", partOf("key", id, number), "body").expect(400, "InvalidArgument")
	}
	c.do("PUT", partOf("key", "other", 1), "body").expect(404, "NoSuchUpload")
	c.do("PUT", partOf("other", id, 1), "body").expect(404, "NoSuchUpload")
	small, end := c.part("key", id, 1, "small"), c.part("key", id, 3, "end")
	for name, one := range map[string]struct{ code, lines string }{
		"no parts":      {"MalformedXML", ""},
		"broken":        {"MalformedXML", "<Part>"},
		"no ETag":       {"MalformedXML", "<Part><PartNumber>1</PartNumber></Part>"},
		"unknown field": {"MalformedXML", strings.Replace(small, "<Part>", "<Part><Size>5</Size>", 1)},
		"number 0":      {"InvalidArgument", strings.Replace(small, ">1<", ">0<", 1)},
		"wrong order":   {"InvalidPartOrder", end + small},
		"twice":         {"InvalidPartOrder", end + end},
		"missing part":  {"InvalidPart", strings.Replace(end, ">3<", ">4<", 1)},
		"other ETag":    {"InvalidPart", strings.Replace(small, ">1<", ">3<", 1)},
		"too small":     {"EntityTooSmall", small + end},
		"checksum":      {"InvalidPart", "<Part><ChecksumCRC32>AAAAAA==</ChecksumCRC32>" + strings.TrimPrefix(end, "<Part>")},
	} {
		if refused := c.complete("key", id, one.lines); refused.status != 400 || refused.element("Code") != one.code {
			t.Errorf("%s: answered %d %s, expected %s", name, refused.status, refused.body, one.code)
		}
	}
	c.do("POST", "/bucket/key?uploadId="+id, "").expect(400, "InvalidRequest")
	c.complete("key", id, end, objectSize, "4").expect(400, "InvalidRequest")
	c.complete("key", id, end, objectSize, "x").expect(400, "InvalidRequest")
	c.complete("other", id, end).expect(404, "NoSuchUpload")
	c.do("GET", "/bucket/key", "").expect(404, "NoSuchKey")
	// None of it has cost the upload its parts. One small part is enough, whatever its number.
	c.complete("key", id, strings.ReplaceAll(end, `"`, ""), objectSize, "3").expect(200, "")
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody("end")
}

func TestConditionalCompletes(t *testing.T) {
	c := newBucket(t)
	none := []string{"If-None-Match", "*"}
	begin := func() (string, string) {
		id := c.start("key")
		return id, c.part("key", id, 1, "parts")
	}
	id, line := begin()
	c.complete("key", id, line, "If-Match", `"other"`).expect(404, "NoSuchKey")
	c.complete("key", id, line, none...).expect(200, "")
	id, line = begin()
	c.complete("key", id, line, none...).expect(412, "PreconditionFailed")
	c.complete("key", id, line, "If-Match", `"other"`).expect(412, "PreconditionFailed")
	c.do("PUT", "/bucket/key?acl", "", "x-amz-acl", "public-read").expect(200, "") // is no write of the object
	c.complete("key", id, line, "If-Match", c.do("HEAD", "/bucket/key", "").header.Get("ETag")).expect(200, "")

	// A condition that holds is refused when somebody has written or deleted the key in the meantime.
	id, line = begin()
	etag := c.do("PUT", "/bucket/key", "other").expect(200, "").header.Get("ETag")
	if refused := c.complete("key", id, line, "If-Match", etag).expect(409, "ConditionalRequestConflict"); refused.element("Condition") != "If-Match" {
		t.Errorf("incomplete error %s", refused.body)
	}
	id, line = begin()
	c.do("DELETE", "/bucket/key", "").expect(204, "")
	c.complete("key", id, line, none...).expect(409, "ConditionalRequestConflict")
	c.do("HEAD", "/bucket/key", "").expect(404, "")
	c.complete("key", id, line).expect(200, "")
}

func TestPartCopies(t *testing.T) {
	c := newBucket(t)
	c.do("PUT", "/bucket/a%20b%2Bc", first+"tail").expect(200, "")
	source := []string{copySource, "/bucket/a%20b%2Bc"}
	id := c.start("key", checksumChoice, "SHA256")
	copyPart := func(number int, headers ...string) *answer {
		return c.do("PUT", partOf("key", id, number), "", append(source, headers...)...)
	}
	var lines string
	for number, one := range []struct{ asked, body string }{{fmt.Sprintf("bytes=0-%d", minPart), first + "t"}, {fmt.Sprintf("bytes=%d-%d", minPart+1, minPart+3), "ail"}} {
		copied := copyPart(number+1, copySourceRange, one.asked).expect(200, "")
		if copied.element("ChecksumSHA256") != base64Sum(one.body) || copied.element("LastModified") == "" {
			t.Errorf("the copy of %s gave %s", one.asked, copied.body)
		}
		lines += fmt.Sprintf("<Part><PartNumber>%d</PartNumber><ETag>%s</ETag><ChecksumSHA256>%s</ChecksumSHA256></Part>", number+1, copied.element("ETag"), copied.element("ChecksumSHA256"))
	}
	for asked, code := range map[string]string{
		"0-1": "InvalidArgument", "bytes=1": "InvalidArgument", "bytes=2-1": "InvalidArgument", "bytes=0-1,3-4": "InvalidArgument", "bytes=-5": "InvalidArgument",
		fmt.Sprintf("bytes=0-%d", minPart+4): "InvalidArgument", fmt.Sprintf("bytes=%d-%d", minPart+4, minPart+9): "InvalidRequest",
	} {
		copyPart(3, copySourceRange, asked).expect(400, code)
	}
	copyPart(3, "x-amz-copy-source-if-match", `"other"`).expect(412, "PreconditionFailed")
	c.do("PUT", partOf("key", id, 3), "", copySource, "/bucket/missing").expect(404, "NoSuchKey")
	c.do("PUT", partOf("key", "other", 3), "", source...).expect(404, "NoSuchUpload")
	c.expectFiles(2, "of the source and a copied part")
	c.complete("key", id, lines).expect(200, "")
	c.do("DELETE", "/bucket/a%20b%2Bc", "").expect(204, "")
	c.do("GET", "/bucket/key", "").expect(200, "").expectBody(first + "tail")
	c.expectFiles(1, "of the copied part")
}

func TestReadsByPart(t *testing.T) {
	c := newBucket(t)
	id := c.start("key", checksumChoice, "SHA256")
	digests := []string{base64Sum(first), base64Sum("end")}
	c.complete("key", id, c.part("key", id, 1, first, "x-amz-checksum-sha256", digests[0])+c.part("key", id, 2, "end", "x-amz-checksum-sha256", digests[1])).expect(200, "")
	for i, body := range []string{first, "end"} {
		from := i * minPart
		headers := []string{"x-amz-mp-parts-count", "2", "Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, from+len(body)-1, minPart+3),
			"x-amz-checksum-sha256", digests[i], "x-amz-checksum-type", composite, "Content-Length", fmt.Sprint(len(body))}
		target := fmt.Sprintf("/bucket/key?partNumber=%d", i+1)
		c.do("GET", target, "", "x-amz-checksum-mode", "ENABLED").expect(206, "").expectBody(body).expectHeaders(headers...)
		c.do("HEAD", target, "", "x-amz-checksum-mode", "ENABLED").expect(206, "").expectHeaders(headers...)
	}
	missing := c.do("GET", "/bucket/key?partNumber=3", "").expect(416, "InvalidPartNumber").expectHeaders("x-amz-mp-parts-count", "")
	if missing.element("PartNumberRequested") != "3" || missing.element("ActualPartCount") != "2" {
		t.Errorf("incomplete error %s", missing.body)
	}
	c.do("GET", "/bucket/key?partNumber=1", "", "Range", "bytes=0-1").expect(400, "InvalidRequest")
	c.do("GET", "/bucket/key?partNumber=0", "").expect(400, "InvalidArgument")
	c.do("GET", "/bucket/key?partNumber=1", "", "If-None-Match", "*").expect(304, "").expectHeaders("x-amz-mp-parts-count", "2")

	// SDKs read every object by its parts, so one that came whole is its own first part.
	c.do("PUT", "/bucket/whole", "body").expect(200, "")
	c.do("GET", "/bucket/whole?partNumber=1", "").expect(206, "").expectBody("body").expectHeaders("Content-Range", "bytes 0-3/4", "x-amz-mp-parts-count", "")
	c.do("GET", "/bucket/whole?partNumber=2", "").expect(416, "InvalidPartNumber")

	attributes := func(key string, headers ...string) *answer {
		return c.do("GET", "/bucket/"+key+"?attributes", "", append([]string{wantedAttributes, "ETag,Checksum,ObjectParts,StorageClass,ObjectSize"}, headers...)...)
	}
	for _, one := range []struct {
		headers []string
		found   map[string]string
	}{
		{nil, map[string]string{"PartsCount": "2", "PartNumber": "1,2", "Size": fmt.Sprintf("%d,3", minPart), "IsTruncated": "false", "MaxParts": "1000",
			"ObjectSize": fmt.Sprint(minPart + 3), "StorageClass": "STANDARD"}},
		{[]string{attributesLimit, "1"}, map[string]string{"PartNumber": "1", "NextPartNumberMarker": "1", "IsTruncated": "true"}},
		{[]string{attributesLimit, "1", attributesMarker, "1"}, map[string]string{"PartNumber": "2", "PartNumberMarker": "1", "IsTruncated": "false"}},
	} {
		answer := attributes("key", one.headers...).expect(200, "")
		for name, value := range one.found {
			if found := answer.element(name); found != value {
				t.Errorf("%s is %q with %q, expected %q", name, found, one.headers, value)
			}
		}
	}
	if whole := attributes("whole").expect(200, ""); whole.element("ObjectParts") != "" || whole.element("ETag") != "841a2d689ad86bd1611447453c22c6fc" {
		t.Errorf("the attributes of an object without parts are %s", whole.body)
	}
	c.do("GET", "/bucket/whole?attributes", "").expect(400, "InvalidRequest")
	for _, wrong := range []string{"ETag,Colour", "ETag,,ObjectSize", ""} {
		c.do("GET", "/bucket/whole?attributes", "", wantedAttributes, wrong).expect(400, "InvalidArgument")
	}
	c.do("GET", "/bucket/whole?attributes", "", wantedAttributes, "ETag, ObjectSize,").expect(200, "")
	attributes("missing").expect(404, "NoSuchKey")
}

func TestMultipartChecksums(t *testing.T) {
	c := newBucket(t)
	encoded := func(name string, bodies ...string) (string, []byte) {
		sum := findAlgorithm(name).new()
		for _, body := range bodies {
			io.WriteString(sum, body)
		}
		return base64.StdEncoding.EncodeToString(sum.Sum(nil)), sum.Sum(nil)
	}
	for _, one := range []struct{ name, asked, kind string }{
		{"CRC32", "", composite}, {"CRC32C", "", composite}, {"SHA1", "", composite}, {"SHA256", composite, composite},
		{"CRC32", fullObject, fullObject}, {"CRC32C", fullObject, fullObject}, {"CRC64NVME", "", fullObject},
	} {
		header := checksumHeader(one.name)
		choice := []string{checksumChoice, one.name}
		if one.asked != "" {
			choice = append(choice, checksumType, one.asked)
		}
		c.do("POST", "/bucket/key?uploads", "", choice...).expect(200, "").expectHeaders(checksumChoice, one.name, checksumType, one.kind)
		id := c.start("key", choice...)
		firstValue, firstRaw := encoded(one.name, first)
		endValue, endRaw := encoded(one.name, "end")
		expected, _ := encoded(one.name, first, "end")
		if one.kind == composite {
			expected, _ = encoded(one.name, string(firstRaw), string(endRaw))
			expected += "-2"
		}
		c.do("PUT", partOf("key", id, 1), "end", header, firstValue).expect(400, "BadDigest")
		other := map[bool]string{true: "SHA1", false: "SHA256"}[one.name == "SHA256"]
		otherValue, _ := encoded(other, "end")
		c.do("PUT", partOf("key", id, 1), "end", checksumHeader(other), otherValue).expect(400, "InvalidRequest")
		// The server computes what the client leaves out.
		c.do("PUT", partOf("key", id, 2), "end").expect(200, "").expectHeaders(header, endValue)
		lines := c.part("key", id, 1, first, header, firstValue) + c.part("key", id, 2, "end", header, endValue)

		if one.kind == composite {
			c.complete("key", id, strings.Replace(lines, "<Checksum"+one.name+">"+endValue+"</Checksum"+one.name+">", "", 1)).expect(400, "InvalidRequest")
		}
		c.complete("key", id, strings.Replace(lines, firstValue, endValue, 1)).expect(400, "InvalidPart")
		c.complete("key", id, lines, header, endValue).expect(400, "BadDigest")
		c.complete("key", id, lines, checksumType, map[string]string{composite: fullObject, fullObject: composite}[one.kind]).expect(400, "InvalidRequest")
		done := c.complete("key", id, lines, header, expected, checksumType, one.kind).expect(200, "")
		if done.element("Checksum"+one.name) != expected || done.element("ChecksumType") != one.kind {
			t.Errorf("%s %s gave %s, expected %s", one.name, one.kind, done.body, expected)
		}
		c.do("HEAD", "/bucket/key", "", "x-amz-checksum-mode", "ENABLED").expectHeaders(header, expected, checksumType, one.kind)
	}

	// Without an algorithm the object gets the checksum that AWS computes for every object.
	id := c.start("key")
	line := c.part("key", id, 1, "end")
	value, _ := encoded(defaultChecksum, "end")
	c.complete("key", id, line).expect(200, "")
	c.do("HEAD", "/bucket/key", "", "x-amz-checksum-mode", "ENABLED").expectHeaders(checksumHeader(defaultChecksum), value, checksumType, fullObject)

	// S3 fails when the parts of a composite checksum are not numbered 1, 2, 3 and so on.
	id = c.start("key", checksumChoice, "CRC32")
	value, _ = encoded("CRC32", "end")
	c.complete("key", id, c.part("key", id, 2, "end", "x-amz-checksum-crc32", value)).expect(500, "InternalError")
}

func TestListsOfUploads(t *testing.T) {
	c := newBucket(t)
	ids := map[string]string{} // the key of each upload
	var expected []string
	for _, key := range []string{"a", "b+c", "b c", "folder/1", "folder/1", "folder/1", "folder/2", "z"} {
		id := c.start(url.PathEscape(key), "x-amz-storage-class", "STANDARD_IA")
		ids[id] = key
		expected = append(expected, id)
	}
	ended := c.start("a")
	c.do("DELETE", "/bucket/a?uploadId="+ended, "").expect(204, "")
	slices.SortStableFunc(expected, func(a, b string) int { return strings.Compare(ids[a], ids[b]) })
	next := func(page *answer) string {
		return "&key-marker=" + url.QueryEscape(page.element("NextKeyMarker")) + "&upload-id-marker=" + page.element("NextUploadIdMarker")
	}
	for limit := range len(expected) + 1 {
		var found []string
		follow := ""
		for range expected {
			page := c.do("GET", fmt.Sprintf("/bucket?uploads&max-uploads=%d%s", limit+1, follow), "").expect(200, "")
			found = append(found, page.elements("UploadId")...)
			if page.element("IsTruncated") == "false" {
				break
			}
			follow = next(page)
		}
		if !slices.Equal(found, expected) {
			t.Errorf("pages of %d uploads gave %q, expected %q", limit+1, found, expected)
		}
	}
	page := c.do("GET", "/bucket?uploads&delimiter=%2F&encoding-type=url&key-marker=a", "").expect(200, "")
	for name, value := range map[string]string{"Key": "b+c,b%2Bc,z", "Prefix": "folder/", "KeyMarker": "a", "IsTruncated": "false", "StorageClass": "STANDARD_IA,STANDARD_IA,STANDARD_IA"} {
		if found := page.element(name); found != value {
			t.Errorf("%s is %q, expected %q", name, found, value)
		}
	}
	c.do("GET", "/bucket?uploads&key-marker=a&upload-id-marker=other", "").expect(400, "InvalidArgument")
	// The marker of an upload that has ended since the last page is still good.
	c.do("DELETE", "/bucket/z?uploadId="+expected[len(expected)-1], "").expect(204, "")
	if found := c.do("GET", "/bucket?uploads&key-marker=a&upload-id-marker="+ended+"&prefix=folder", "").expect(200, "").elements("UploadId"); len(found) != 4 {
		t.Errorf("found the uploads %q", found)
	}
	c.do("GET", "/missing?uploads", "").expect(404, "NoSuchBucket")

	id := c.start("key", checksumChoice, "CRC32")
	for _, number := range []int{10000, 2, 11} {
		c.part("key", id, number, "body")
	}
	var numbers []string
	for marker, truncated := "0", "true"; truncated == "true"; {
		page := c.do("GET", "/bucket/key?max-parts=1&part-number-marker="+marker+"&uploadId="+id, "").expect(200, "")
		if page.element("ETag") != `"841a2d689ad86bd1611447453c22c6fc"` || page.element("Size") != "4" || page.element("ChecksumAlgorithm") != "CRC32" || page.element("ChecksumCRC32") == "" {
			t.Fatalf("a page of parts gave %s", page.body)
		}
		numbers = append(numbers, page.elements("PartNumber")...)
		marker, truncated = page.element("NextPartNumberMarker"), page.element("IsTruncated")
	}
	if !slices.Equal(numbers, []string{"2", "11", "10000"}) {
		t.Errorf("found the parts %q", numbers)
	}
	c.do("GET", "/bucket/key?max-parts=x&uploadId="+id, "").expect(400, "InvalidArgument")
	c.do("GET", "/bucket/key?uploadId=other", "").expect(404, "NoSuchUpload")
}
