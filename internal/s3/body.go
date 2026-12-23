package s3

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const (
	streaming         = "STREAMING-"
	signedChunks      = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	signedWithTrailer = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	plainWithTrailer  = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	awsChunked        = "aws-chunked"

	maxUpload  = 5 << 30 // in one request
	copyBuffer = 256 << 10
	maxTrailer = 16 << 10
)

// received is what is known about a body once all of it has arrived.
type received struct {
	size     int64
	md5      []byte
	checksum checksum
}

// receive reads the body into a writer, without the framing that some clients put around it, and
// checks everything the client said about it. The algorithm is the one to compute when the client
// names none, or nothing.
func (c *call) receive(into io.Writer, algorithm string) (received, error) {
	var result received
	claimedMD5, err := c.claimedMD5()
	if err != nil {
		return result, err
	}
	claimed, err := c.claimedChecksum()
	if err != nil {
		return result, err
	}
	payload := c.header("x-amz-content-sha256")
	body, trailer, announced, err := c.unframe(payload)
	if err != nil {
		return result, err
	}

	if claimed.algorithm != nil {
		algorithm = claimed.name
	}
	sums := newSums(algorithm)
	writers := []io.Writer{sums}
	var payloadSum hash.Hash
	if isHash(payload) {
		payloadSum = sha256.New()
		writers = append(writers, payloadSum)
	}
	buffer := make([]byte, min(max(announced, 512), copyBuffer))
	result.size, err = io.CopyBuffer(io.MultiWriter(append(writers, into)...), body, buffer)
	var known *failure
	switch {
	case errors.As(err, &known):
		return result, err
	case errors.Is(err, io.ErrUnexpectedEOF), err == nil && result.size != announced:
		return result, incompleteBody()
	case err != nil:
		return result, err
	}

	if payloadSum != nil {
		if computed := hex.EncodeToString(payloadSum.Sum(nil)); !strings.EqualFold(computed, payload) {
			return result, badRequest("XAmzContentSHA256Mismatch", "The provided 'x-amz-content-sha256' header does not match what was computed.",
				"ClientComputedContentSHA256", payload, "S3ComputedContentSHA256", computed)
		}
	}
	result.md5, result.checksum = sums.md5.Sum(nil), sums.result()
	if claimedMD5 != nil && !bytes.Equal(claimedMD5, result.md5) {
		expected := c.header("Content-MD5")
		if c.operation.name == "PutObject" {
			expected = hex.EncodeToString(claimedMD5) // the only operation in which AWS spells it so
		}
		return result, badRequest("BadDigest", "The Content-MD5 you specified did not match what we received.",
			"ExpectedDigest", expected, "CalculatedDigest", base64.StdEncoding.EncodeToString(result.md5))
	}
	if claimed.trailing {
		if claimed.value = trailer[checksumHeader(claimed.name)]; claimed.value == "" {
			return result, badRequest("MalformedTrailerError", "The request contained trailing data that was not well-formed or did not conform to our published schema.")
		}
		if err := claimed.checkForm(); err != nil {
			return result, err
		}
	}
	if claimed.value != "" && claimed.value != result.checksum.Value {
		return result, badRequest("BadDigest", "The "+claimed.name+" you specified did not match the calculated checksum.")
	}
	return result, nil
}

func incompleteBody() error {
	return badRequest("IncompleteBody", "You did not provide the number of bytes specified by the Content-Length HTTP header")
}

func (c *call) claimedMD5() ([]byte, error) {
	values := c.request.Header.Values("Content-MD5")
	if len(values) == 0 {
		return nil, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(values[0])
	if err != nil || len(decoded) != md5.Size {
		return nil, badRequest("InvalidDigest", "The Content-MD5 you specified was invalid.", "Content-MD5", values[0])
	}
	return decoded, nil
}

// unframe returns a reader of the bytes that are meant, the trailer that is filled once they are
// read, and their number.
func (c *call) unframe(payload string) (io.Reader, map[string]string, int64, error) {
	refuse := func(err error) (io.Reader, map[string]string, int64, error) { return nil, nil, 0, err }
	size, length := c.request.ContentLength, c.header("x-amz-decoded-content-length")
	switch {
	case payload == signedChunks, payload == signedWithTrailer, payload == plainWithTrailer:
	case strings.HasPrefix(payload, streaming):
		return refuse(unsupported("a body of the form " + payload))
	case payload != "" && payload != unsigned && !isHash(payload):
		return refuse(invalidArgument("x-amz-content-sha256 must be UNSIGNED-PAYLOAD, STREAMING-UNSIGNED-PAYLOAD-TRAILER, STREAMING-AWS4-HMAC-SHA256-PAYLOAD, STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER, or a valid sha256 value.",
			"x-amz-content-sha256", payload))
	case isHash(payload) || length == "":
		// Without another length, only the framing of HTTP itself can be around the body, which S3 refuses.
		if size < 0 {
			return refuse(unimplementedHeader("Transfer-Encoding"))
		}
		return c.request.Body, nil, size, checkSize(size)
	}
	size, err := strconv.ParseInt(length, 10, 64)
	if err != nil || size < 0 {
		return refuse(missingLength())
	}
	body := &chunks{source: bufio.NewReader(c.request.Body), trailer: map[string]string{}}
	if s := &c.signature; s.key != nil && payload != plainWithTrailer && payload != unsigned && payload != "" {
		body.signature, body.previous, body.sum = s, s.value, sha256.New()
	}
	return body, body.trailer, size, checkSize(size)
}

func checkSize(size int64) error {
	if size > maxUpload {
		return badRequest("EntityTooLarge", "Your proposed upload exceeds the maximum allowed size",
			"ProposedSize", strconv.FormatInt(size, 10), "MaxSizeAllowed", strconv.Itoa(maxUpload))
	}
	return nil
}

func (c *call) requireLength() error {
	if _, found := c.request.Header["Content-Length"]; !found && c.request.ContentLength == 0 {
		return missingLength()
	}
	return nil
}

func missingLength() error {
	return fail(http.StatusLengthRequired, "MissingContentLength", "You must provide the Content-Length HTTP header.")
}

func isHash(payload string) bool {
	_, err := hex.DecodeString(payload)
	return err == nil && len(payload) == sha256.Size*2
}

// chunks takes the framing off a body of the form aws-chunked: a line with the size of each chunk,
// a last chunk of size 0, and perhaps a trailer.
type chunks struct {
	source  *bufio.Reader
	left    int64 // of the current chunk
	begun   bool
	ended   bool
	trailer map[string]string

	signature *signature // is nil when the chunks are not signed, or not with our key pair
	previous  string     // Each signature covers the one before it.
	claimed   string
	sum       hash.Hash
}

func (r *chunks) Read(b []byte) (int, error) {
	for r.left == 0 {
		if r.ended {
			return 0, io.EOF
		}
		if err := r.next(); err != nil {
			return 0, unexpectedEnd(err)
		}
	}
	n, err := r.source.Read(b[:min(int64(len(b)), r.left)])
	r.left -= int64(n)
	if r.sum != nil {
		r.sum.Write(b[:n])
	}
	return n, unexpectedEnd(err)
}

// unexpectedEnd marks a body that ends before its last chunk.
func unexpectedEnd(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// next finishes the current chunk and reads the line of the following one.
func (r *chunks) next() error {
	if r.begun {
		if _, err := io.ReadFull(r.source, make([]byte, len("\r\n"))); err != nil {
			return err
		}
		if err := r.checkChunk(); err != nil {
			return err
		}
	}
	line, err := r.source.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		return incompleteBody()
	}
	if err != nil {
		return err
	}
	size, extension, _ := strings.Cut(strings.TrimSpace(string(line)), ";")
	if r.left, err = strconv.ParseInt(size, 16, 64); err != nil || r.left < 0 {
		return incompleteBody()
	}
	r.begun = true
	r.claimed = strings.TrimPrefix(extension, "chunk-signature=")
	if r.left > 0 {
		return nil
	}
	r.ended = true
	if err := r.checkChunk(); err != nil {
		return err
	}
	return r.readTrailer()
}

// checkChunk checks the signature of the chunk that was read.
func (r *chunks) checkChunk() error {
	if r.signature == nil {
		return nil
	}
	sum := hex.EncodeToString(r.sum.Sum(nil))
	r.sum.Reset()
	return r.checkSignature("AWS4-HMAC-SHA256-PAYLOAD", digest(nil), sum)
}

func (r *chunks) checkSignature(kind string, content ...string) error {
	toSign := strings.Join(append([]string{kind, r.signature.time, r.signature.scope(), r.previous}, content...), "\n")
	expected := hex.EncodeToString(hash256(r.signature.key, toSign))
	if !hmac.Equal([]byte(expected), []byte(r.claimed)) {
		return fail(http.StatusForbidden, "SignatureDoesNotMatch",
			"The request signature we calculated does not match the signature you provided. Check your key and signing method.",
			"AWSAccessKeyId", r.signature.accessKey, "StringToSign", toSign, "SignatureProvided", r.claimed)
	}
	r.previous = expected
	return nil
}

func (r *chunks) readTrailer() error {
	rest, err := io.ReadAll(io.LimitReader(r.source, maxTrailer))
	if err != nil {
		return err
	}
	var signed strings.Builder
	for line := range strings.SplitSeq(string(rest), "\n") {
		name, value, found := strings.Cut(strings.TrimSpace(line), ":")
		name, value = strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(value)
		if !found {
			continue
		}
		if name == "x-amz-trailer-signature" {
			r.claimed = value
			continue
		}
		r.trailer[name] = value
		signed.WriteString(name + ":" + value + "\n")
	}
	if r.signature == nil || len(r.trailer) == 0 {
		return nil
	}
	return r.checkSignature("AWS4-HMAC-SHA256-TRAILER", digest([]byte(signed.String())))
}
