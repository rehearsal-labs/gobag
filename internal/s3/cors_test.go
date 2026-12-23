package s3

import (
	"strings"
	"testing"
	"time"
)

func corsDocument(rules ...string) string {
	return `<CORSConfiguration xmlns="` + namespace + `"><CORSRule>` + strings.Join(rules, "</CORSRule><CORSRule>") + "</CORSRule></CORSConfiguration>"
}

func TestCORSConfiguration(t *testing.T) {
	c := newBucket(t)
	c.do("GET", "/bucket?cors", "").expect(404, "NoSuchCORSConfiguration")
	c.do("PUT", "/missing?cors", corsDocument("")).expect(404, "NoSuchBucket")
	const stored = "<ID>one</ID><AllowedOrigin>https://*.example.com</AllowedOrigin><AllowedMethod>GET</AllowedMethod><AllowedMethod>PUT</AllowedMethod>" +
		"<MaxAgeSeconds>0</MaxAgeSeconds><ExposeHeader>ETag</ExposeHeader><AllowedHeader>x-*</AllowedHeader>"
	c.do("PUT", "/bucket?cors", corsDocument(stored)).expect(200, "").expectBody("")

	const origin, method = "<AllowedOrigin>*</AllowedOrigin>", "<AllowedMethod>GET</AllowedMethod>"
	for _, refused := range []struct{ code, document string }{
		{"MalformedXML", ""},
		{"MalformedXML", "<CORSConfiguration/>"},
		{"MalformedXML", corsDocument(origin)},
		{"MalformedXML", corsDocument(method)},
		{"MalformedXML", corsDocument(origin + method + "<Unknown/>")},
		{"MalformedXML", corsDocument(origin + method + "<MaxAgeSeconds>long</MaxAgeSeconds>")},
		{"InvalidRequest", corsDocument(origin + "<AllowedMethod>PATCH</AllowedMethod>")},
		{"InvalidRequest", corsDocument("<AllowedOrigin>https://*.a.*</AllowedOrigin>" + method)},
		{"InvalidRequest", corsDocument(origin + method + "<AllowedHeader>*-*</AllowedHeader>")},
		{"InvalidRequest", corsDocument(origin + method + "<ExposeHeader>x-*</ExposeHeader>")},
		{"InvalidRequest", corsDocument("<ID>a</ID>"+origin+method, "<ID>a</ID>"+origin+method)},
		{"InvalidRequest", corsDocument("<ID>" + strings.Repeat("a", 256) + "</ID>" + origin + method)},
		{"InvalidRequest", corsDocument(strings.Split(strings.Repeat(","+origin+method, 101), ",")[1:]...)},
	} {
		c.do("PUT", "/bucket?cors", refused.document).expect(400, refused.code)
	}
	// A refused document leaves the stored one.
	c.do("GET", "/bucket?cors", "").expect(200, "").expectBody(xmlHeader + corsDocument(stored))
	c.do("DELETE", "/bucket?cors", "").expect(204, "")
	c.do("DELETE", "/bucket?cors", "").expect(204, "")
	c.do("GET", "/bucket?cors", "").expect(404, "NoSuchCORSConfiguration")
}

func TestCORSRequests(t *testing.T) {
	c := newBucket(t)
	c.do("PUT", "/bucket/key", "body").expect(200, "")
	ask := func(method, target string, headers ...string) *answer {
		return c.send(c.request(method, target, "", headers...))
	}
	page := []string{"Origin", "https://app.example.com"}
	refused := func(a *answer, kind, why string) {
		t.Helper()
		a.expect(403, "AccessForbidden").expectHeaders("Access-Control-Allow-Origin", "", "Vary", "")
		if a.element("ResourceType") != kind || !strings.HasPrefix(a.element("Message"), "CORSResponse: "+why) {
			t.Errorf("unexpected refusal %s", a.body)
		}
	}
	ask("OPTIONS", "/bucket/key").expect(400, "BadRequest")
	refused(ask("OPTIONS", "/missing/key", page...), "BUCKET", "Bucket not found")
	refused(ask("OPTIONS", "/bucket/key", page...), "BUCKET", "CORS is not enabled")
	c.do("GET", "/bucket/key", "", page...).expect(200, "").expectHeaders("Access-Control-Allow-Origin", "", "Vary", "")

	c.do("PUT", "/bucket?cors", corsDocument(
		"<AllowedOrigin>http://other.test</AllowedOrigin><AllowedOrigin>https://*.example.com</AllowedOrigin><AllowedMethod>GET</AllowedMethod>"+
			"<AllowedMethod>PUT</AllowedMethod><AllowedHeader>X-Amz-*</AllowedHeader><ExposeHeader>ETag</ExposeHeader><ExposeHeader>x-amz-id-2</ExposeHeader>"+
			"<MaxAgeSeconds>300</MaxAgeSeconds>",
		"<AllowedOrigin>*</AllowedOrigin><AllowedMethod>HEAD</AllowedMethod>")).expect(200, "")

	// The query of the real request may name parts and signatures, which a preflight does not check.
	ask("OPTIONS", "/bucket/key?partNumber=1&uploadId=a&X-Amz-Signature=b", append(page, "Access-Control-Request-Method", "PUT",
		"Access-Control-Request-Headers", "x-amz-date, X-AMZ-ACL")...).expect(200, "").expectBody("").expectHeaders(
		"Access-Control-Allow-Origin", "https://app.example.com", "Access-Control-Allow-Methods", "GET, PUT", "Access-Control-Allow-Headers", "x-amz-date, x-amz-acl",
		"Access-Control-Expose-Headers", "ETag, x-amz-id-2", "Access-Control-Max-Age", "300", "Access-Control-Allow-Credentials", "true",
		"Vary", "Origin, Access-Control-Request-Headers, Access-Control-Request-Method")
	ask("OPTIONS", "/bucket", "Origin", "null", "Access-Control-Request-Method", "HEAD").expect(200, "").
		expectHeaders("Access-Control-Allow-Origin", "*", "Access-Control-Allow-Credentials", "", "Access-Control-Max-Age", "", "Access-Control-Allow-Headers", "")
	refused(ask("OPTIONS", "/bucket/key", append(page, "Access-Control-Request-Method", "DELETE")...), "OBJECT", "This CORS request is not allowed.")
	refused(ask("OPTIONS", "/bucket", append(page, "Access-Control-Request-Method", "PUT", "Access-Control-Request-Headers", "content-type")...), "BUCKET", "This CORS request is not allowed.")
	ask("OPTIONS", "/bucket", page...).expect(400, "BadRequest")
	refused(ask("OPTIONS", "/bucket", "Origin", "https://APP.EXAMPLE.COM", "Access-Control-Request-Method", "GET"), "BUCKET", "This CORS request is not allowed.")

	// A page can read every answer, errors included, or it could not tell what went wrong.
	allowed := []string{"Access-Control-Allow-Origin", "https://app.example.com", "Access-Control-Expose-Headers", "ETag, x-amz-id-2"}
	c.do("GET", "/bucket/key", "", page...).expect(200, "").expectBody("body").expectHeaders(allowed...)
	c.do("GET", "/bucket/missing", "", page...).expect(404, "NoSuchKey").expectHeaders(allowed...)
	c.do("GET", "/bucket/key?unheard-of", "", page...).expect(501, "NotImplemented").expectHeaders(allowed...)
	ask("GET", "/bucket/key", page...).expect(403, "AccessDenied").expectHeaders(allowed...)
	expired := c.request("GET", presign(c, "GET", "/bucket/key", time.Now().Add(-time.Hour), "1"), "", page...)
	c.send(expired).expect(403, "AccessDenied").expectHeaders(allowed...)
	c.do("DELETE", "/bucket/missing", "", page...).expect(204, "").expectHeaders("Access-Control-Allow-Origin", "", "Vary", "")
}
