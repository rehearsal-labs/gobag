package s3

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	// olderParameters hold the signature of an address that was presigned with version 2.
	olderParameters = []string{"AWSAccessKeyId", "Signature", "Expires"}

	// resourceParameters are part of what version 2 signs. It leaves out every other parameter.
	resourceParameters = []string{"accelerate", "acl", "analytics", "attributes", "cors", "delete", "encryption", "intelligent-tiering",
		"inventory", "legal-hold", "lifecycle", "location", "logging", "metrics", "notification", "object-lock", "ownershipControls",
		"partNumber", "policy", "policyStatus", "publicAccessBlock", "replication", "requestPayment", "response-cache-control",
		"response-content-disposition", "response-content-encoding", "response-content-language", "response-content-type",
		"response-expires", "restore", "retention", "select", "select-type", "tagging", "torrent", "uploadId", "uploads", "versionId",
		"versioning", "versions", "website"}
)

// isOlderAddress reports whether the address was presigned with version 2.
func (c *call) isOlderAddress() bool {
	return slices.ContainsFunc(c.query, func(one parameter) bool { return slices.Contains(olderParameters, one.name) })
}

// isSignatureParameter names the parameters of version 2, which start without x-. An SDK also leaves
// the two headers in the address that it signed besides those of Amazon.
func (c *call) isSignatureParameter(name string) bool {
	return slices.Contains(olderParameters, name) ||
		c.isOlderAddress() && (strings.EqualFold(name, "Content-Type") || strings.EqualFold(name, "Content-MD5"))
}

func (c *call) authenticateOlderHeader(value string) error {
	colon := strings.LastIndexByte(value, ':')
	if colon < 1 {
		return invalidArgument("AWS authorization header is invalid.  Expected AwsAccessKeyId:signature", "Authorization", "AWS "+value)
	}
	c.signature = signature{accessKey: value[:colon], value: value[colon+1:], region: defaultRegion}
	if !c.isOurs() {
		return nil
	}
	if _, err := c.signedAt(); err != nil {
		return err
	}
	date := c.request.Header.Get("Date")
	if c.request.Header.Get("X-Amz-Date") != "" {
		date = "" // It is signed among the headers of Amazon.
	}
	return c.verifyOlder(date)
}

func (c *call) authenticateOlderAddress() error {
	fields := map[string]string{}
	for _, name := range olderParameters {
		if fields[name], _ = c.parameter(name); fields[name] == "" {
			return fail(http.StatusForbidden, "AccessDenied", "Query-string authentication requires the Signature, Expires and AWSAccessKeyId parameters")
		}
	}
	c.signature = signature{accessKey: fields["AWSAccessKeyId"], value: fields["Signature"], region: defaultRegion, presigned: true}
	// S3 takes no moment behind the year 2038 here.
	seconds, err := strconv.ParseInt(fields["Expires"], 10, 32)
	if err != nil {
		return fail(http.StatusForbidden, "AccessDenied", "Invalid date (should be seconds since epoch): "+fields["Expires"])
	}
	if now, expires := c.server.now(), time.Unix(seconds, 0); now.After(expires) {
		return hasExpired(expires, now)
	}
	if !c.isOurs() {
		return nil
	}
	return c.verifyOlder(fields["Expires"])
}

// verifyOlder computes the signature again. The date is the one of the header, or the end of the time
// in which an address can be used.
func (c *call) verifyOlder(date string) error {
	amazon := map[string]string{}
	// The first value counts, as it does where the headers are used.
	add := func(name, value string) {
		lower := strings.ToLower(name)
		if _, found := amazon[lower]; !found && strings.HasPrefix(lower, "x-amz-") {
			amazon[lower] = strings.TrimSpace(value)
		}
	}
	for name, values := range c.request.Header {
		add(name, strings.Join(values, ","))
	}
	if c.signature.presigned {
		for _, one := range c.query {
			add(one.name, one.value)
		}
	}
	var headers strings.Builder
	for _, name := range slices.Sorted(maps.Keys(amazon)) {
		headers.WriteString(name + ":" + amazon[name] + "\n")
	}

	named := slices.DeleteFunc(slices.Clone(c.query), func(one parameter) bool { return !slices.Contains(resourceParameters, one.name) })
	slices.SortFunc(named, compareParameters)
	parameters := make([]string, len(named))
	for i, one := range named {
		parameters[i] = one.name
		if one.value != "" {
			parameters[i] += "=" + one.value
		}
	}
	query := ""
	if len(parameters) > 0 {
		query = "?" + strings.Join(parameters, "&")
	}
	bucket := ""
	if c.inHost {
		bucket = "/" + c.bucket
	}

	var toSign string
	decoded, _ := url.PathUnescape(c.path)
	for _, path := range []string{encodePath(decoded), c.path} {
		toSign = strings.Join([]string{c.request.Method, c.request.Header.Get("Content-MD5"), c.request.Header.Get("Content-Type"), date,
			headers.String() + bucket + path + query}, "\n")
		if c.signature.matchesOlder(c.server.credentials.SecretAccessKey, toSign) {
			return nil
		}
	}
	return c.signature.mismatch(toSign)
}

func (s *signature) matchesOlder(secret, toSign string) bool {
	sum := hmac.New(sha1.New, []byte(secret))
	sum.Write([]byte(toSign))
	return hmac.Equal([]byte(base64.StdEncoding.EncodeToString(sum.Sum(nil))), []byte(s.value))
}
