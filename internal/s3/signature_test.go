package s3

import (
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// signer signs as the clients do. TestPublishedExamples proves it against the examples in Amazon's
// documentation, which the server has to accept too.
type signer struct {
	pair   Credentials
	region string
	at     time.Time
	last   string
}

func (s *signer) scope() string {
	return s.at.UTC().Format("20060102") + "/" + s.region + "/s3/aws4_request"
}

func (s *signer) sign(kind string, content ...string) string {
	key := []byte("AWS4" + s.pair.SecretAccessKey)
	for part := range strings.SplitSeq(s.scope(), "/") {
		key = hash256(key, part)
	}
	toSign := kind + "\n" + s.at.UTC().Format(signatureTime) + "\n" + s.scope() + "\n" + strings.Join(content, "\n")
	s.last = hex.EncodeToString(hash256(key, toSign))
	return s.last
}

func (s *signer) request(request *http.Request, query string, names []string, payload string) string {
	var headers strings.Builder
	for _, name := range names {
		value := strings.Join(strings.Fields(request.Header.Get(name)), " ")
		if name == "host" {
			value = request.Host
		}
		if name == "content-length" {
			value = fmt.Sprint(request.ContentLength)
		}
		headers.WriteString(name + ":" + value + "\n")
	}
	canonical := strings.Join([]string{request.Method, request.URL.EscapedPath(), query, headers.String(), strings.Join(names, ";"), payload}, "\n")
	return s.sign(signatureV4, digest([]byte(canonical)))
}

func sign(request *http.Request, pair Credentials, region string, at time.Time) *signer {
	s := &signer{pair: pair, region: region, at: at}
	if request.Header.Get("X-Amz-Content-Sha256") == "" {
		request.Header.Set("X-Amz-Content-Sha256", unsigned)
	}
	request.Header.Set("X-Amz-Date", at.UTC().Format(signatureTime))
	names := []string{"host"}
	for name := range request.Header {
		names = append(names, strings.ToLower(name))
	}
	slices.Sort(names)
	query := strings.ReplaceAll(request.URL.Query().Encode(), "+", "%20")
	request.Header.Set("Authorization", fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s", signatureV4,
		pair.AccessKeyID, s.scope(), strings.Join(names, ";"), s.request(request, query, names, request.Header.Get("X-Amz-Content-Sha256"))))
	return s
}

// presign returns the target of a presigned address. The parameters are names and values in turn.
func presign(c *client, method, path string, at time.Time, expires string, parameters ...string) string {
	s := &signer{pair: c.pair, region: c.region, at: at}
	query := url.Values{"X-Amz-Algorithm": {signatureV4}, "X-Amz-Credential": {c.pair.AccessKeyID + "/" + s.scope()},
		"X-Amz-Date": {at.UTC().Format(signatureTime)}, "X-Amz-Expires": {expires}, "X-Amz-SignedHeaders": {"host"}}
	for i := 0; i < len(parameters); i += 2 {
		query.Set(parameters[i], parameters[i+1])
	}
	encoded := strings.ReplaceAll(query.Encode(), "+", "%20")
	request := c.request(method, path, "")
	return path + "?" + encoded + "&X-Amz-Signature=" + s.request(request, encoded, []string{"host"}, unsigned)
}

// The signatures here are printed in the Amazon S3 API Reference, under "Authenticating Requests".
// The bucket of the first examples is in a host name that this server does not know, so a request
// with the right signature gets as far as the missing bucket.
func TestPublishedExamples(t *testing.T) {
	c := newClient(t)
	day := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	c.server.now = func() time.Time { return day }
	host := []string{"Host", "examplebucket.s3.amazonaws.com", "X-Amz-Date", "20130524T000000Z"}
	empty := digest(nil)
	authorization := func(headers, signature string) []string {
		return []string{"Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=" + headers + ",Signature=" + signature}
	}
	const get = "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	read := func(signature string) *answer {
		headers := append(slices.Clone(host), "Range", "bytes=0-9", "X-Amz-Content-Sha256", empty)
		return c.send(c.request("GET", "/test.txt", "", append(headers, authorization("host;range;x-amz-content-sha256;x-amz-date", signature)...)...))
	}
	read(get).expect(404, "NoSuchBucket")
	read(strings.Replace(get, "f", "e", 1)).expect(403, "SignatureDoesNotMatch")

	address := "/test.txt?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request" +
		"&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host" +
		"&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"
	c.send(c.request("GET", address, "", host[:2]...)).expect(404, "NoSuchBucket")

	if s := (&signer{pair: pair, region: defaultRegion, at: day}); true {
		request := c.request("GET", "/test.txt", "", append(slices.Clone(host), "Range", "bytes=0-9", "X-Amz-Content-Sha256", empty)...)
		if made := s.request(request, "", []string{"host", "range", "x-amz-content-sha256", "x-amz-date"}, empty); made != get {
			t.Errorf("the signer of these tests made %s, expected %s", made, get)
		}
	}

	create := c.request("PUT", "/examplebucket", "")
	sign(create, pair, defaultRegion, day)
	c.send(create).expect(200, "")
	body := strings.Repeat("a", 65536) + strings.Repeat("a", 1024)
	for _, example := range []struct {
		payload, headers, seed string
		chunks                 [3]string
		trailer                string
	}{
		{signedChunks, "content-encoding;content-length;host;x-amz-content-sha256;x-amz-date;x-amz-decoded-content-length;x-amz-storage-class",
			"4f232c4386841ef735655705268965c44a0e4690baa4adea153f7db9fa80a0a9",
			[3]string{"ad80c730a21e5b8d04586a2213dd63b9a0e99e0e2307b0ade35a65485a288648",
				"0055627c9e194cb4542bae2aa5492e3c1575bbb81b612b7d234b86a503ef5497", "b6c6ea8a5354eaf15b3cb7646744f4275b71ea724fed81ceb9323e279d449df9"}, ""},
		{signedWithTrailer, "content-encoding;host;x-amz-content-sha256;x-amz-date;x-amz-decoded-content-length;x-amz-storage-class;x-amz-trailer",
			"106e2a8a18243abcf37539882f36619c00e2dfc72633413f02d3b74544bfeb8e",
			[3]string{"b474d8862b1487a5145d686f57f013e54db672cee1c953b3010fb58501ef5aa2",
				"1c1344b170168f8e65b41376b44b20fe354e373826ccbbe2c1d40a8cae51e5c7", "2ca2aba2005185cf7159c6277faf83795951dd77a3a99e6e65d5c9f85863f992"},
			"x-amz-checksum-crc32c:sOO8/Q==\r\nx-amz-trailer-signature:d81f82fc3505edab99d459891051a732e8730629a2e4a59689829ca17fe2e435\r\n"},
	} {
		framed := "10000;chunk-signature=" + example.chunks[0] + "\r\n" + body[:65536] + "\r\n" +
			"400;chunk-signature=" + example.chunks[1] + "\r\n" + body[65536:] + "\r\n" +
			"0;chunk-signature=" + example.chunks[2] + "\r\n" + example.trailer + "\r\n"
		headers := append([]string{"Host", "s3.amazonaws.com", "X-Amz-Date", "20130524T000000Z", "X-Amz-Storage-Class", "REDUCED_REDUNDANCY",
			"X-Amz-Content-Sha256", example.payload, "Content-Encoding", awsChunked, "X-Amz-Decoded-Content-Length", "66560"}, authorization(example.headers, example.seed)...)
		if example.trailer != "" {
			headers = append(headers, "X-Amz-Trailer", "x-amz-checksum-crc32c")
		}
		c.send(c.request("PUT", "/examplebucket/chunkObject.txt", framed, headers...)).expect(200, "")
		changed := strings.Replace(framed, "aa\r\n0;", "ab\r\n0;", 1)
		c.send(c.request("PUT", "/examplebucket/chunkObject.txt", changed, headers...)).expect(403, "SignatureDoesNotMatch")
	}
}

func TestSignatures(t *testing.T) {
	c := newBucket(t)
	c.do("PUT", "/bucket/a key", "", "X-Amz-Meta-Spaces", "one   two").expect(200, "")
	c.do("GET", "/bucket?prefix=a%20&delimiter=%2F", "").expect(200, "")

	forged := *c
	forged.pair.SecretAccessKey = "wrong"
	refused := forged.do("GET", "/bucket/key", "").expect(403, "SignatureDoesNotMatch")
	if refused.element("AWSAccessKeyId") != pair.AccessKeyID || !strings.HasPrefix(refused.element("StringToSign"), signatureV4) || refused.element("CanonicalRequest") == "" {
		t.Errorf("incomplete error %s", refused.body)
	}
	// The secret of another pair is unknown, so nothing says that its signature is wrong.
	stranger := *c
	stranger.pair = Credentials{"another", "secret"}
	stranger.do("GET", "/bucket", "").expect(200, "")

	c.send(c.request("GET", "/bucket", "")).expect(403, "AccessDenied")
	late := c.request("GET", "/bucket", "")
	sign(late, pair, defaultRegion, time.Now().Add(-20*time.Minute))
	c.send(late).expect(403, "RequestTimeTooSkewed")
	added := c.request("PUT", "/bucket/key", "")
	sign(added, pair, defaultRegion, time.Now())
	added.Header.Set("X-Amz-Acl", "public-read")
	if refused := c.send(added).expect(403, "AccessDenied"); refused.element("HeadersNotSigned") != "x-amz-acl" {
		t.Errorf("incomplete error %s", refused.body)
	}
	c.send(c.request("GET", "/bucket", "", "Authorization", "Basic abc")).expect(400, "InvalidArgument")
	c.send(c.request("GET", "/bucket", "", "Authorization", signatureV4+" Credential=a/b, SignedHeaders=host, Signature=c")).expect(400, "AuthorizationHeaderMalformed")
}

func TestPresignedAddresses(t *testing.T) {
	c := newBucket(t)
	send := func(method, target, body string) *answer { return c.send(c.request(method, target, body)) }
	now := time.Now()
	// The SDK for JavaScript moves headers into the query, with a checksum that is not of this body.
	send("PUT", presign(c, "PUT", "/bucket/key", now, "60", "x-amz-meta-color", "blue", "x-amz-meta-color-of", "sky", "x-amz-acl", "public-read",
		"x-amz-checksum-crc32", "AAAAAA==", "x-amz-sdk-checksum-algorithm", "CRC32", "x-id", "PutObject"), "body").expect(200, "")
	c.do("GET", "/bucket/key?acl", "").expect(200, "")
	send("GET", presign(c, "GET", "/bucket/key", now, "60", "response-content-type", "text/plain", "response-expires", "soon"), "").
		expect(200, "").expectBody("body").expectHeaders("x-amz-meta-color", "blue", "Content-Type", "text/plain", "Expires", "soon")

	address := presign(c, "GET", "/bucket/key", now, "60")
	send("GET", address+"0", "").expect(403, "SignatureDoesNotMatch")
	send("PUT", address, "changed").expect(403, "SignatureDoesNotMatch")
	send("GET", strings.Replace(address, "X-Amz-Expires=60&", "", 1), "").expect(400, "AuthorizationQueryParametersError")
	for _, seconds := range []string{"-1", "604801", "99999999999999999999", "soon"} {
		send("GET", presign(c, "GET", "/bucket/key", now, seconds), "").expect(400, "AuthorizationQueryParametersError")
	}
	send("GET", presign(c, "GET", "/bucket/key", now, "0"), "").expect(403, "AccessDenied")
	send("GET", presign(c, "GET", "/bucket/key", now.Add(20*time.Minute), "60"), "").expect(403, "AccessDenied")
	// The time limit counts for a pair that Gobag does not know, too.
	stranger := *c
	stranger.pair = Credentials{"another", "secret"}
	for _, one := range []*client{c, &stranger} {
		send("GET", presign(one, "GET", "/bucket/key", now, "60"), "").expect(200, "")
		expired := send("GET", presign(one, "GET", "/bucket/key", now.Add(-time.Minute), "30"), "").expect(403, "AccessDenied")
		if expired.element("Message") != "Request has expired" || expired.element("X-Amz-Expires") != "30" {
			t.Errorf("incomplete error %s", expired.body)
		}
	}
}
