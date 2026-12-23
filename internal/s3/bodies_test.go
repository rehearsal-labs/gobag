package s3

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"
)

// framed sends a body in chunks, with a signature for each when the form asks for one.
func (c *client) framed(payload, target string, chunks []string, trailer string, headers ...string) *answer {
	c.t.Helper()
	size := len(strings.Join(chunks, ""))
	headers = append([]string{"X-Amz-Content-Sha256", payload, "X-Amz-Decoded-Content-Length", fmt.Sprint(size)}, headers...)
	if name, _, found := strings.Cut(trailer, ":"); found {
		headers = append(headers, "X-Amz-Trailer", name)
	}
	request := c.request("PUT", target, "", headers...)
	s := sign(request, c.pair, c.region, time.Now())
	var body strings.Builder
	for _, chunk := range append(chunks, "") {
		fmt.Fprintf(&body, "%x", len(chunk))
		if payload != plainWithTrailer {
			body.WriteString(";chunk-signature=" + s.sign("AWS4-HMAC-SHA256-PAYLOAD", s.last, digest(nil), digest([]byte(chunk))))
		}
		body.WriteString("\r\n" + chunk)
		if chunk != "" {
			body.WriteString("\r\n")
		}
	}
	if trailer != "" {
		body.WriteString(trailer + "\r\n")
		if payload == signedWithTrailer {
			body.WriteString("x-amz-trailer-signature:" + s.sign("AWS4-HMAC-SHA256-TRAILER", s.last, digest([]byte(trailer+"\n"))) + "\r\n")
		}
	}
	body.WriteString("\r\n")
	filled := c.request("PUT", target, body.String())
	filled.Header = request.Header
	return c.send(filled)
}

func TestBodyForms(t *testing.T) {
	c := newBucket(t)
	chunks := []string{strings.Repeat("a", 70_000), "b", strings.Repeat("c", 9_000)}
	whole := strings.Join(chunks, "")
	sum := newSums("CRC32")
	sum.Write([]byte(whole))
	trailer := "x-amz-checksum-crc32:" + sum.result().Value
	wrong := "x-amz-checksum-crc32:AAAAAA=="

	for name, write := range map[string]func(target string) *answer{
		"hash":     func(target string) *answer { return c.do("PUT", target, whole) },
		"unsigned": func(target string) *answer { return c.do("PUT", target, whole, "X-Amz-Content-Sha256", unsigned) },
		"signed": func(target string) *answer {
			return c.framed(signedChunks, target, chunks, "", "Content-Encoding", awsChunked)
		},
		"signed-trailer": func(target string) *answer {
			return c.framed(signedWithTrailer, target, chunks, trailer, "Content-Encoding", awsChunked)
		},
		"plain-trailer": func(target string) *answer {
			return c.framed(plainWithTrailer, target, chunks, trailer, "Content-Encoding", awsChunked)
		},
		"compressed": func(target string) *answer {
			return c.framed(plainWithTrailer, target, chunks, trailer, "Content-Encoding", awsChunked+",gzip")
		},
	} {
		write("/bucket/"+name).expect(200, "")
		// The transport unpacks what it asked for itself, so this one says that it takes gzip.
		read := c.do("GET", "/bucket/"+name, "", "X-Amz-Checksum-Mode", "ENABLED", "Accept-Encoding", "gzip").expect(200, "").expectBody(whole)
		encoding := map[string]string{"compressed": "gzip"}[name]
		read.expectHeaders("Content-Encoding", encoding, "Content-Length", fmt.Sprint(len(whole)), "x-amz-checksum-type", fullObject)
	}

	// Some send the encoding without the framing.
	c.do("PUT", "/bucket/plain", whole, "Content-Encoding", "gzip, "+awsChunked).expect(200, "")
	c.do("HEAD", "/bucket/plain", "").expectHeaders("Content-Encoding", "gzip", "Content-Length", fmt.Sprint(len(whole)))

	c.do("PUT", "/bucket/bad", "body", "X-Amz-Trailer", "x-amz-checksum-crc32").expect(400, "MalformedTrailerError")
	c.framed(plainWithTrailer, "/bucket/bad", chunks, wrong).expect(400, "BadDigest")
	c.framed(signedWithTrailer, "/bucket/bad", chunks, wrong).expect(400, "BadDigest")
	c.framed(plainWithTrailer, "/bucket/bad", chunks, "x-amz-checksum-crc32:AAAA").expect(400, "InvalidRequest")
	c.framed(plainWithTrailer, "/bucket/bad", chunks, "x-amz-checksum-sha512:AAAA").expect(501, "NotImplemented")
	c.framed(plainWithTrailer, "/bucket/bad", chunks, trailer, "X-Amz-Decoded-Content-Length", "5").expect(400, "IncompleteBody")
	c.do("PUT", "/bucket/bad", "20\r\ntoo short\r\n", "X-Amz-Content-Sha256", plainWithTrailer, "X-Amz-Decoded-Content-Length", "32").expect(400, "IncompleteBody")
	c.do("PUT", "/bucket/bad", "body", "X-Amz-Content-Sha256", digest([]byte("other"))).expect(400, "XAmzContentSHA256Mismatch")
	c.do("PUT", "/bucket/bad", "body", "X-Amz-Content-Sha256", "nonsense").expect(400, "InvalidArgument")
	c.do("GET", "/bucket/bad", "").expect(404, "NoSuchKey")
}

func TestChecksums(t *testing.T) {
	c := newBucket(t)
	const body = "123456789"
	// The published check values of the algorithms, for this body.
	for name, value := range map[string]string{
		"crc32": "cbf43926", "crc32c": "e3069283", "crc64nvme": "ae8b14860a799888",
		"sha1":   "f7c3bc1d808e04732adf679965ccc34ca7ae3441",
		"sha256": "15e2b0d3c33891ebb0f1ef609ec419420c20e320ce94c65fbc8c3312448eb225",
	} {
		decoded, _ := hex.DecodeString(value)
		header, encoded := "x-amz-checksum-"+name, base64.StdEncoding.EncodeToString(decoded)
		c.do("PUT", "/bucket/"+name, body, header, encoded).expect(200, "").expectHeaders(header, encoded, "x-amz-checksum-type", fullObject)
		c.do("HEAD", "/bucket/"+name, "", "x-amz-checksum-mode", "ENABLED").expect(200, "").expectHeaders(header, encoded)
		c.do("GET", "/bucket/"+name, "").expect(200, "").expectHeaders(header, "")
		c.do("GET", "/bucket/"+name, "", "x-amz-checksum-mode", "ENABLED", "Range", "bytes=0-1").expect(206, "").expectHeaders(header, "")
		if refused := c.do("PUT", "/bucket/bad", "other", header, encoded).expect(400, "BadDigest"); refused.element("Message") !=
			"The "+strings.ToUpper(name)+" you specified did not match the calculated checksum." {
			t.Errorf("unexpected message in %s", refused.body)
		}
		c.do("PUT", "/bucket/bad", body, header, "nonsense").expect(400, "InvalidRequest")
	}
	c.do("PUT", "/bucket/default", body).expect(200, "").expectHeaders("x-amz-checksum-crc64nvme", "rosUhgp5mIg=")
	c.do("PUT", "/bucket/bad", body, "x-amz-checksum-crc32", "y/Q5Jg==", "x-amz-checksum-crc32c", "4waSgw==").expect(400, "InvalidRequest")
	c.do("PUT", "/bucket/bad", body, "x-amz-checksum-sha512", "AAAA").expect(501, "NotImplemented")
	if keys := c.do("GET", "/bucket", "").element("ChecksumAlgorithm"); keys != "CRC32,CRC32C,CRC64NVME,CRC64NVME,SHA1,SHA256" {
		t.Errorf("the listing shows the checksums %s", keys)
	}

	sum := md5.Sum([]byte(body))
	right := base64.StdEncoding.EncodeToString(sum[:])
	c.do("PUT", "/bucket/md5", body, "Content-MD5", right).expect(200, "").expectHeaders("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
	c.do("PUT", "/bucket/bad", "other", "Content-MD5", right).expect(400, "BadDigest")
	c.do("PUT", "/bucket/bad", body, "Content-MD5", "AAAA").expect(400, "InvalidDigest")
	c.do("GET", "/bucket/bad", "").expect(404, "NoSuchKey")
}

func base64Sum(body string) string {
	decoded, _ := hex.DecodeString(digest([]byte(body)))
	return base64.StdEncoding.EncodeToString(decoded)
}
