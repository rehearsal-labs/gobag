package s3

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	signatureV4   = "AWS4-HMAC-SHA256"
	unsigned      = "UNSIGNED-PAYLOAD"
	signatureTime = "20060102T150405Z"
	maxSkew       = 15 * time.Minute
	maxExpiry     = 7 * 24 * time.Hour
)

// signature is what a request says about who sent it. It is empty for an anonymous request.
type signature struct {
	accessKey string
	day       string
	region    string
	service   string
	headers   []string // the names that are signed
	value     string
	time      string
	presigned bool
	key       []byte // signs the chunks of the body. It is nil when the key pair is not ours.
}

func (s *signature) scope() string {
	return strings.Join([]string{s.day, s.region, s.service, "aws4_request"}, "/")
}

// authenticate reads the signature from the header or from the query, and checks it when it was made
// with the key pair that Gobag gave out.
func (c *call) authenticate() error {
	header := c.request.Header.Get("Authorization")
	algorithm, presigned := c.parameter("X-Amz-Algorithm")
	if _, found := c.parameter("X-Amz-Signature"); found {
		presigned = true
	}
	older := c.isOlderAddress()
	switch {
	case header != "" && (presigned || older):
		return invalidArgument("Only one auth mechanism allowed; only the X-Amz-Algorithm query parameter, Signature query string parameter or the Authorization header should be specified", "Authorization", header)
	case strings.HasPrefix(header, "AWS "):
		return c.authenticateOlderHeader(strings.TrimPrefix(header, "AWS "))
	case strings.HasPrefix(header, "AWS4-ECDSA") || strings.HasPrefix(algorithm, "AWS4-ECDSA"):
		return unsupported("signature version 4A")
	case presigned:
		return c.authenticateAddress(algorithm)
	case older:
		return c.authenticateOlderAddress()
	case strings.HasPrefix(header, signatureV4+" "):
		return c.authenticateHeader(strings.TrimPrefix(header, signatureV4+" "))
	case header != "":
		return invalidArgument("Unsupported Authorization Type", "Authorization", header)
	}
	return nil
}

func (c *call) authenticateHeader(value string) error {
	malformed := func(why string, details ...string) error {
		return badRequest("AuthorizationHeaderMalformed", "The authorization header is malformed; "+why, details...)
	}
	fields := map[string]string{}
	for part := range strings.SplitSeq(value, ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		fields[name] = value
	}
	for _, name := range []string{"Credential", "SignedHeaders", "Signature"} {
		if fields[name] == "" {
			return malformed("the header requires three components: Credential, SignedHeaders, and Signature.")
		}
	}
	if !c.signature.read(fields["Credential"], fields["SignedHeaders"], fields["Signature"]) {
		return malformed(`the Credential is mal-formed; expecting "<YOUR-AKID>/YYYYMMDD/REGION/SERVICE/aws4_request".`)
	}
	if c.signature.region == "aws-global" {
		return malformed("the region 'aws-global' is wrong; expecting '"+defaultRegion+"'", "Region", defaultRegion)
	}
	if !c.isOurs() {
		return nil
	}
	sent, err := c.signedAt()
	if err != nil {
		return err
	}
	c.signature.time = sent.UTC().Format(signatureTime)
	if day := c.signature.time[:8]; day != c.signature.day {
		return malformed(fmt.Sprintf("Invalid credential date %q. This date is not the same as X-Amz-Date: %q.", c.signature.day, day))
	}
	payload := c.request.Header.Get("X-Amz-Content-Sha256")
	if payload == "" {
		return badRequest("InvalidRequest", "Missing required header for this request: x-amz-content-sha256")
	}
	return c.verify(payload)
}

// signedAt returns the time in the headers of a signed request, which must be close to now.
func (c *call) signedAt() (time.Time, error) {
	date := cmp.Or(c.request.Header.Get("X-Amz-Date"), c.request.Header.Get("Date"))
	sent, err := time.Parse(signatureTime, date)
	if err != nil {
		sent, err = mail.ParseDate(date)
	}
	if err != nil {
		return sent, fail(http.StatusForbidden, "AccessDenied", "AWS authentication requires a valid Date or x-amz-date header")
	}
	if now := c.server.now(); now.Sub(sent).Abs() > maxSkew {
		return sent, fail(http.StatusForbidden, "RequestTimeTooSkewed", "The difference between the request time and the current time is too large.",
			"RequestTime", sent.UTC().Format(signatureTime), "ServerTime", now.UTC().Format(time.RFC3339),
			"MaxAllowedSkewMilliseconds", strconv.FormatInt(maxSkew.Milliseconds(), 10))
	}
	return sent, nil
}

func (c *call) authenticateAddress(algorithm string) error {
	malformed := func(why string) error { return badRequest("AuthorizationQueryParametersError", why) }
	fields := map[string]string{}
	for _, name := range []string{"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Signature", "X-Amz-Date", "X-Amz-SignedHeaders", "X-Amz-Expires"} {
		if fields[name], _ = c.parameter(name); fields[name] == "" {
			return malformed("Query-string authentication version 4 requires the X-Amz-Algorithm, X-Amz-Credential, X-Amz-Signature, X-Amz-Date, X-Amz-SignedHeaders, and X-Amz-Expires parameters.")
		}
	}
	if algorithm != signatureV4 {
		return malformed(`X-Amz-Algorithm only supports "AWS4-HMAC-SHA256 and AWS4-ECDSA-P256-SHA256"`)
	}
	c.signature.presigned = true
	if !c.signature.read(fields["X-Amz-Credential"], fields["X-Amz-SignedHeaders"], fields["X-Amz-Signature"]) {
		return malformed(`Error parsing the X-Amz-Credential parameter; the Credential is mal-formed; expecting "<YOUR-AKID>/YYYYMMDD/REGION/SERVICE/aws4_request".`)
	}
	sent, err := time.Parse(signatureTime, fields["X-Amz-Date"])
	if err != nil {
		return malformed(`X-Amz-Date must be in the ISO8601 Long Format "yyyyMMdd'T'HHmmss'Z'"`)
	}
	c.signature.time = fields["X-Amz-Date"]
	if c.signature.time[:8] != c.signature.day {
		return malformed(fmt.Sprintf("Invalid credential date %q. This date is not the same as X-Amz-Date: %q.", c.signature.day, c.signature.time[:8]))
	}
	seconds, err := strconv.ParseInt(fields["X-Amz-Expires"], 10, 64)
	switch {
	case err != nil && !errors.Is(err, strconv.ErrRange):
		return malformed("X-Amz-Expires should be a number")
	case seconds < 0:
		return malformed("X-Amz-Expires must be non-negative")
	case seconds > int64(maxExpiry/time.Second):
		return malformed("X-Amz-Expires must be less than a week (in seconds); that is, the given X-Amz-Expires must be less than 604800 seconds")
	}
	now, expires := c.server.now(), sent.Add(time.Duration(seconds)*time.Second)
	if now.After(expires) {
		return hasExpired(expires, now, "X-Amz-Expires", fields["X-Amz-Expires"])
	}
	if sent.Sub(now) > maxSkew {
		return fail(http.StatusForbidden, "AccessDenied", "Request is not valid yet")
	}
	if !c.isOurs() {
		return nil
	}
	return c.verify(cmp.Or(c.header("x-amz-content-sha256"), unsigned))
}

func hasExpired(at, now time.Time, details ...string) error {
	return fail(http.StatusForbidden, "AccessDenied", "Request has expired",
		append(details, "Expires", at.UTC().Format(time.RFC3339), "ServerTime", now.UTC().Format(time.RFC3339))...)
}

// read takes a credential of the form key/day/region/service/aws4_request.
func (s *signature) read(credential, headers, value string) bool {
	parts := strings.Split(credential, "/")
	// Only the access key itself may hold a slash.
	last := len(parts) - 1
	if last < 4 || parts[last] != "aws4_request" || len(parts[last-3]) != 8 {
		return false
	}
	s.accessKey = strings.Join(parts[:last-3], "/")
	s.day, s.region, s.service = parts[last-3], parts[last-2], parts[last-1]
	s.headers, s.value = strings.Split(strings.ToLower(headers), ";"), value
	return s.accessKey != ""
}

// isOurs reports whether the request was signed with the pair that Gobag gave out. The secret of
// another pair is unknown here, so its signature cannot be checked.
func (c *call) isOurs() bool { return c.signature.accessKey == c.server.credentials.AccessKeyID }

// verify computes the signature again. The payload is the hash of the body, or what stands for it.
func (c *call) verify(payload string) error {
	s := &c.signature
	var forgotten []string
	for name := range c.request.Header {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-") && lower != "x-amz-content-sha256" && !slices.Contains(s.headers, lower) {
			forgotten = append(forgotten, lower)
		}
	}
	if !slices.Contains(s.headers, "host") {
		forgotten = append(forgotten, "host")
	}
	if len(forgotten) > 0 {
		slices.Sort(forgotten)
		return fail(http.StatusForbidden, "AccessDenied", "There were headers present in the request which were not signed",
			"HeadersNotSigned", strings.Join(forgotten, ", "))
	}

	key := s.signingKey(c.server.credentials.SecretAccessKey)
	// Clients sign the path as they send it, or as AWS would spell it.
	var canonical, toSign string
	decoded, _ := url.PathUnescape(c.path)
	for _, path := range []string{encodePath(decoded), c.path} {
		canonical = c.canonicalRequest(path, payload)
		toSign = strings.Join([]string{signatureV4, s.time, s.scope(), digest([]byte(canonical))}, "\n")
		if hmac.Equal([]byte(hex.EncodeToString(hash256(key, toSign))), []byte(s.value)) {
			s.key = key
			return nil
		}
	}
	return s.mismatch(toSign, "CanonicalRequest", canonical, "CanonicalRequestBytes", fmt.Sprintf("% x", canonical))
}

func (s *signature) signingKey(secret string) []byte {
	key := hash256([]byte("AWS4"+secret), s.day)
	for _, part := range []string{s.region, s.service, "aws4_request"} {
		key = hash256(key, part)
	}
	return key
}

// mismatch refuses a signature and shows what it should have covered.
func (s *signature) mismatch(toSign string, details ...string) error {
	return fail(http.StatusForbidden, "SignatureDoesNotMatch",
		"The request signature we calculated does not match the signature you provided. Check your key and signing method.",
		append([]string{"AWSAccessKeyId", s.accessKey, "StringToSign", toSign, "SignatureProvided", s.value,
			"StringToSignBytes", fmt.Sprintf("% x", toSign)}, details...)...)
}

func (c *call) canonicalRequest(path, payload string) string {
	var parameters []parameter
	for _, one := range c.query {
		if one.name != "X-Amz-Signature" {
			parameters = append(parameters, parameter{encode(one.name), encode(one.value)})
		}
	}
	slices.SortFunc(parameters, compareParameters)
	query := make([]string, len(parameters))
	for i, one := range parameters {
		query[i] = one.name + "=" + one.value
	}
	var headers strings.Builder
	for _, name := range c.signature.headers {
		values := c.headers.Values(name)
		switch name {
		case "host":
			values = []string{c.request.Host}
		case "transfer-encoding":
			values = c.request.TransferEncoding
		}
		trimmed := make([]string, len(values))
		for i, value := range values {
			trimmed[i] = strings.Join(strings.Fields(value), " ")
		}
		headers.WriteString(name + ":" + strings.Join(trimmed, ",") + "\n")
	}
	return strings.Join([]string{c.request.Method, path, strings.Join(query, "&"), headers.String(), strings.Join(c.signature.headers, ";"), payload}, "\n")
}

// compareParameters sorts as AWS does, by name and then by value. Sorting the joined pairs would put a
// name behind a longer one that starts with it and goes on with "-", which is smaller than "=".
func compareParameters(a, b parameter) int {
	return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.value, b.value))
}

func hash256(key []byte, value string) []byte {
	sum := hmac.New(sha256.New, key)
	sum.Write([]byte(value))
	return sum.Sum(nil)
}

func digest(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

// encode spells a value as AWS does in signatures and in listings with encoding-type=url.
func encode(value string) string {
	var encoded strings.Builder
	for i := range len(value) {
		one := value[i]
		if 'a' <= one && one <= 'z' || 'A' <= one && one <= 'Z' || '0' <= one && one <= '9' || strings.IndexByte("-._~", one) >= 0 {
			encoded.WriteByte(one)
		} else {
			fmt.Fprintf(&encoded, "%%%02X", one)
		}
	}
	return encoded.String()
}

func encodePath(path string) string { return strings.ReplaceAll(encode(path), "%2F", "/") }
