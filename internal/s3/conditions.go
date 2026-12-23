package s3

import (
	"net/http"
	"slices"
	"strings"
	"time"
)

// The headers of a condition on the source of a copy start with this.
const sourcePrefix = "x-amz-copy-source-"

var (
	readConditions   = []string{"if-match", "if-none-match", "if-modified-since", "if-unmodified-since"}
	sourceConditions = []string{sourcePrefix + "if-match", sourcePrefix + "if-none-match", sourcePrefix + "if-modified-since", sourcePrefix + "if-unmodified-since"}
)

// checkRead compares an object with the four conditions of a read. A condition on the ETag makes the
// one on the date that belongs to it count for nothing.
func (c *call) checkRead(found *object, prefix string) error {
	match, noneMatch := c.header(prefix+"if-match"), c.header(prefix+"if-none-match")
	if match != "" && !matches(match, found.ETag) {
		return preconditionFailed(prefix + "If-Match")
	}
	if since, known := parseDate(c.header(prefix + "if-unmodified-since")); match == "" && known && found.Modified.After(since) {
		return preconditionFailed(prefix + "If-Unmodified-Since")
	}
	unchanged := func(name string) error {
		if prefix != "" {
			return preconditionFailed(prefix + name)
		}
		c.set("ETag", quote(found.ETag))
		c.set("Last-Modified", httpDate(found.Modified))
		c.showPartCount(found)
		return fail(http.StatusNotModified, "NotModified", "Not Modified")
	}
	if noneMatch != "" {
		if matches(noneMatch, found.ETag) {
			return unchanged("If-None-Match")
		}
		return nil
	}
	// A date in the future says nothing about the past.
	if since, known := parseDate(c.header(prefix + "if-modified-since")); known && !since.After(time.Now()) && !found.Modified.After(since) {
		return unchanged("If-Modified-Since")
	}
	return nil
}

func parseDate(value string) (time.Time, bool) {
	parsed, err := http.ParseTime(value)
	return parsed, err == nil
}

func httpDate(t time.Time) string { return t.UTC().Format(http.TimeFormat) }

func quote(etag string) string { return `"` + etag + `"` }

func unquote(etag string) string { return strings.Trim(strings.TrimSpace(etag), `"`) }

func matches(wanted, etag string) bool {
	return slices.ContainsFunc(strings.Split(wanted, ","), func(one string) bool {
		one = unquote(one)
		return one == "*" || one == etag
	})
}

// writeCondition reads the condition of a write. S3 takes only "*" in If-None-Match, only an ETag in
// If-Match, and only one of the two.
func (c *call) writeCondition() (condition, error) {
	match, noneMatch := c.header("If-Match"), c.header("If-None-Match")
	refused := func(name string) error {
		return unimplementedHeader(name, "additionalMessage", "We don't accept the provided value of "+name+" header for this API")
	}
	switch {
	case match != "" && noneMatch != "":
		return nil, unimplementedHeader("If-Match,If-None-Match", "additionalMessage", "Multiple conditional request headers present in the request")
	case noneMatch != "" && noneMatch != "*":
		return nil, refused("If-None-Match")
	case match == "*":
		return nil, refused("If-Match")
	case noneMatch != "":
		return func(current *object) error {
			if current != nil {
				return preconditionFailed("If-None-Match")
			}
			return nil
		}, nil
	case match != "":
		return func(current *object) error {
			if current == nil {
				return noSuchKey(c.key)
			}
			return ifMatch(match, current)
		}, nil
	}
	return always, nil
}

func always(*object) error { return nil }

func ifMatch(wanted string, current *object) error {
	if current != nil && !matches(wanted, current.ETag) {
		return preconditionFailed("If-Match")
	}
	return nil
}
