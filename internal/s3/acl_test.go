package s3

import "testing"

// A request without a signature gets what a grant to everyone opens, and nothing else.
func TestAnonymousAccess(t *testing.T) {
	c := newBucket(t)
	anonymous := func(method, target, body string, headers ...string) *answer {
		return c.send(c.request(method, target, body, headers...))
	}
	c.do("PUT", "/bucket/closed", "closed").expect(200, "")
	c.do("PUT", "/bucket/open", "open", "x-amz-acl", "public-read").expect(200, "")
	c.do("PUT", "/bucket/members", "members", "x-amz-acl", "authenticated-read").expect(200, "")

	anonymous("GET", "/bucket/open", "").expect(200, "").expectBody("open")
	anonymous("HEAD", "/bucket/open", "").expect(200, "")
	anonymous("GET", "/bucket/open?response-content-type=text/html", "").expect(400, "InvalidRequest")
	for _, refused := range []struct{ method, target string }{
		{"GET", "/bucket/closed"}, {"GET", "/bucket/members"}, {"GET", "/bucket/open?acl"}, {"PUT", "/bucket/open"}, {"DELETE", "/bucket/open"},
		// Whoever may not list the bucket does not learn which keys it has.
		{"GET", "/bucket/missing"}, {"GET", "/bucket"}, {"GET", "/bucket?list-type=2"}, {"GET", "/bucket?location"}, {"PUT", "/another"}, {"DELETE", "/bucket"}, {"GET", "/"},
	} {
		anonymous(refused.method, refused.target, "").expect(403, "AccessDenied")
	}
	anonymous("GET", "/missing", "").expect(404, "NoSuchBucket")
	c.do("GET", "/bucket/open", "").expect(200, "").expectBody("open")

	c.do("PUT", "/bucket?acl", "", "x-amz-acl", "public-read").expect(200, "")
	if keys := anonymous("GET", "/bucket?list-type=2", "").expect(200, "").elements("Key"); len(keys) != 3 {
		t.Errorf("listed %q", keys)
	}
	anonymous("GET", "/bucket/missing", "").expect(404, "NoSuchKey")
	anonymous("GET", "/bucket/closed", "").expect(403, "AccessDenied")
	anonymous("PUT", "/bucket/new", "body").expect(403, "AccessDenied")

	c.do("PUT", "/bucket?acl", "", "x-amz-acl", "public-read-write").expect(200, "")
	anonymous("PUT", "/bucket/new", "body").expect(200, "")
	anonymous("GET", "/bucket/new", "").expect(403, "AccessDenied")
	c.do("GET", "/bucket/new", "").expect(200, "").expectBody("body")
	anonymous("PUT", "/bucket/copy", "", copySource, "/bucket/closed").expect(403, "AccessDenied")
	anonymous("PUT", "/bucket/new?acl", "", "x-amz-acl", "public-read").expect(403, "AccessDenied")
	anonymous("PUT", "/bucket?acl", "", "x-amz-acl", "private").expect(403, "AccessDenied")
	anonymous("DELETE", "/bucket/new", "").expect(204, "")
	c.do("GET", "/bucket/new", "").expect(404, "NoSuchKey")

	c.do("PUT", "/bucket?acl", "", "x-amz-acl", "private").expect(200, "")
	anonymous("PUT", "/bucket/new", "body").expect(403, "AccessDenied")
}
