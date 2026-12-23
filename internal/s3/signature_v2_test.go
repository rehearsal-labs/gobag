package s3

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func signOlder(secret, toSign string) string {
	sum := hmac.New(sha1.New, []byte(secret))
	sum.Write([]byte(toSign))
	return base64.StdEncoding.EncodeToString(sum.Sum(nil))
}

// presignOlder returns the target of an address presigned with version 2. The headers and the resource
// are as version 2 signs them.
func presignOlder(c *client, method, headers, resource string, expires time.Time) string {
	seconds := strconv.FormatInt(expires.Unix(), 10)
	separator := "?"
	if strings.Contains(resource, "?") {
		separator = "&"
	}
	return resource + separator + "AWSAccessKeyId=" + c.pair.AccessKeyID + "&Expires=" + seconds +
		"&Signature=" + url.QueryEscape(signOlder(c.pair.SecretAccessKey, method+"\n\n\n"+seconds+"\n"+headers+resource))
}

// The signatures here are printed in the Amazon S3 User Guide, under "Signing and authenticating REST
// requests". The buckets do not exist, so a request with the right signature gets a 404.
func TestPublishedExamplesOfVersion2(t *testing.T) {
	c := newClient(t)
	host := []string{"Host", "johnsmith.localhost"}
	for _, example := range []struct {
		method, target, date, signature string
		headers                         []string
	}{
		{"GET", "/photos/puppy.jpg", "Tue, 27 Mar 2007 19:36:42 +0000", "bWq2s1WEIj+Ydj0vQ697zp+IXMU=", host},
		{"PUT", "/photos/puppy.jpg", "Tue, 27 Mar 2007 21:15:45 +0000", "MyyxeRY7whkBe+bq8fHCL/2kKUg=", append(host, "Content-Type", "image/jpeg")},
		{"GET", "/?prefix=photos&max-keys=50&marker=puppy", "Tue, 27 Mar 2007 19:42:41 +0000", "htDYFYduRNen8P9ZfE/s9SuKy0U=", host},
		{"GET", "/?acl", "Tue, 27 Mar 2007 19:44:46 +0000", "c2WLPFtWHVgbEmeEG93a4cG37dM=", host},
		{"PUT", "/db-backup.dat.gz", "Tue, 27 Mar 2007 21:06:08 +0000", "ilyl83RwaSoYIEdixDQcA4OnAnc=", []string{"Host", "static.johnsmith.net.localhost",
			"x-amz-acl", "public-read", "Content-Type", "application/x-download", "Content-MD5", "4gJE4saaMU4BqNR0kLY+lw==",
			"X-Amz-Meta-ReviewedBy", "joe@johnsmith.net,jane@johnsmith.net", "X-Amz-Meta-FileChecksum", "0x02661779", "X-Amz-Meta-ChecksumAlgorithm", "crc32"}},
	} {
		at, err := time.Parse(time.RFC1123Z, example.date)
		if err != nil {
			t.Fatal(err)
		}
		c.server.now = func() time.Time { return at }
		headers := append([]string{"Date", example.date, "Authorization", "AWS " + pair.AccessKeyID + ":" + example.signature}, example.headers...)
		c.send(c.request(example.method, example.target, "", headers...)).expect(404, "NoSuchBucket")
		c.send(c.request(example.method, example.target, "", append(headers, "Date", at.Add(time.Second).Format(time.RFC1123Z))...)).expect(403, "SignatureDoesNotMatch")
	}
	c.server.now = func() time.Time { return time.Unix(1175139620, 0) }
	c.send(c.request("GET", "/photos/puppy.jpg?AWSAccessKeyId=AKIAIOSFODNN7EXAMPLE&Signature=NpgCjnDzrM%2BWFzoENXmpNDUsSn8%3D&Expires=1175139620", "", host...)).
		expect(404, "NoSuchBucket")
}

func TestSignatureVersion2(t *testing.T) {
	c := newBucket(t)
	send := func(method, target string, headers ...string) *answer {
		return c.send(c.request(method, target, "", headers...))
	}
	soon := time.Now().Add(time.Minute)
	// The SDK for Python moves headers into the address, and signs them as headers.
	target := presignOlder(c, "PUT", "x-amz-acl:public-read\nx-amz-meta-color:blue\n", "/bucket/key", soon) + "&x-amz-meta-color=blue&x-amz-acl=public-read"
	send("PUT", target).expect(200, "")
	send("PUT", target, "x-amz-meta-added", "later").expect(403, "SignatureDoesNotMatch")
	send("PUT", strings.Replace(target, "?", "?x-amz-acl=private&", 1)).expect(403, "SignatureDoesNotMatch")
	send("PUT", target, "Content-Type", "text/plain").expect(403, "SignatureDoesNotMatch")
	send("GET", presignOlder(c, "GET", "", "/bucket/key?response-content-type=text/plain", soon)).
		expect(200, "").expectHeaders("x-amz-meta-color", "blue", "Content-Type", "text/plain")

	date := time.Now().UTC().Format(time.RFC1123Z)
	authorize := func(resource, headers string) []string {
		return []string{"Authorization", "AWS " + pair.AccessKeyID + ":" + signOlder(pair.SecretAccessKey, "GET\n\n\n"+headers+resource)}
	}
	send("GET", "/bucket/key", append(authorize("/bucket/key", date+"\n"), "Date", date)...).expect(200, "")
	send("GET", "/bucket/key", append(authorize("/bucket/key", "\nx-amz-date:"+date+"\n"), "Date", "ignored", "X-Amz-Date", date)...).expect(200, "")
	refused := send("GET", "/bucket/key", append(authorize("/bucket/other", date+"\n"), "Date", date)...).expect(403, "SignatureDoesNotMatch")
	if refused.element("StringToSign") != "GET\n\n\n"+date+"\n/bucket/key" || refused.element("AWSAccessKeyId") != pair.AccessKeyID {
		t.Errorf("incomplete error %s", refused.body)
	}
	late := time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC1123Z)
	send("GET", "/bucket/key", append(authorize("/bucket/key", late+"\n"), "Date", late)...).expect(403, "RequestTimeTooSkewed")
	send("GET", "/bucket/key", "Authorization", "AWS nothing").expect(400, "InvalidArgument")

	// "select" comes before "select-type", although "select-" comes before "select=". The server refuses
	// both by name before it looks at the signature, so this one asks the check itself.
	for order, right := range map[string]bool{"select=1&select-type=2": true, "select-type=2&select=1": false} {
		one := &call{server: c.server, request: c.request("POST", "/", ""), path: "/bucket/key", query: []parameter{{"select-type", "2"}, {"select", "1"}}}
		one.signature.value = signOlder(pair.SecretAccessKey, "POST\n\n\n\n/bucket/key?"+order)
		if err := one.verifyOlder(""); (err == nil) != right {
			t.Errorf("a signature of %s gave %v", order, err)
		}
	}

	stranger := *c
	stranger.pair = Credentials{"another", "secret"}
	for _, one := range []*client{c, &stranger} {
		send("GET", presignOlder(one, "GET", "", "/bucket/key", soon)).expect(200, "")
		expired := send("GET", presignOlder(one, "GET", "", "/bucket/key", soon.Add(-time.Hour))).expect(403, "AccessDenied")
		if expired.element("Message") != "Request has expired" || expired.element("Expires") == "" {
			t.Errorf("incomplete error %s", expired.body)
		}
	}
	for _, query := range []string{"AWSAccessKeyId=a&Signature=b", "Expires=1&AWSAccessKeyId=a", "AWSAccessKeyId=a&Signature=b&Expires=soon", "AWSAccessKeyId=a&Signature=b&Expires=4732867559"} {
		send("GET", "/bucket/key?"+query).expect(403, "AccessDenied")
	}
}
