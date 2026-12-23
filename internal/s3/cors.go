package s3

import (
	"cmp"
	"encoding/xml"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

const (
	maxRules  = 100
	maxRuleID = 255
)

// corsRule says which web pages of other sites may use a bucket, in the order of S3's own document.
type corsRule struct {
	ID            string `xml:",omitempty"`
	AllowedOrigin []string
	AllowedMethod []string
	MaxAgeSeconds *int64
	ExposeHeader  []string
	AllowedHeader []string
}

func init() {
	serve("GetBucketCors", getBucketCORS)
	serve("PutBucketCors", putBucketCORS)
	serve("DeleteBucketCors", deleteBucketCORS)
}

// preflight answers a browser that asks what a page may do before it sends the request itself.
func (c *call) preflight() error {
	if c.request.Header.Get("Origin") == "" {
		return badRequest("BadRequest", "Insufficient information. Origin request header needed.")
	}
	if err := c.share(); err != nil {
		return err
	}
	c.begin(http.StatusOK)
	return nil
}

// share adds the headers by which a browser lets the page at Origin use the answer. It fails if no rule
// of the bucket allows that. The page then gets the answer without the headers, which it cannot read.
func (c *call) share() error {
	method := cmp.Or(c.request.Header.Get("Access-Control-Request-Method"), c.request.Method)
	refuse := func(why, kind string) error {
		return fail(http.StatusForbidden, "AccessForbidden", "CORSResponse: "+why, "Method", method, "ResourceType", kind)
	}
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return refuse("Bucket not found", "BUCKET")
	}
	rules := bucket.rules()
	if rules == nil {
		return refuse("CORS is not enabled for this bucket.", "BUCKET")
	}
	if method == http.MethodOptions {
		return badRequest("BadRequest", "Invalid Access-Control-Request-Method: null")
	}
	origin, headers := c.request.Header.Get("Origin"), []string{}
	for one := range strings.SplitSeq(c.request.Header.Get("Access-Control-Request-Headers"), ",") {
		if one = strings.ToLower(strings.TrimSpace(one)); one != "" {
			headers = append(headers, one)
		}
	}
	for _, rule := range rules {
		at := slices.IndexFunc(rule.AllowedOrigin, func(pattern string) bool { return fits(pattern, origin) })
		if at < 0 || !slices.Contains(rule.AllowedMethod, method) || !rule.allowsHeaders(headers) {
			continue
		}
		if rule.AllowedOrigin[at] == "*" {
			origin = "*"
		} else {
			c.set("Access-Control-Allow-Credentials", "true")
		}
		c.set("Access-Control-Allow-Origin", origin)
		c.set("Access-Control-Allow-Methods", strings.Join(rule.AllowedMethod, ", "))
		if len(headers) > 0 {
			c.set("Access-Control-Allow-Headers", strings.Join(headers, ", "))
		}
		if len(rule.ExposeHeader) > 0 {
			c.set("Access-Control-Expose-Headers", strings.Join(rule.ExposeHeader, ", "))
		}
		if rule.MaxAgeSeconds != nil {
			c.set("Access-Control-Max-Age", strconv.FormatInt(*rule.MaxAgeSeconds, 10))
		}
		c.set("Vary", "Origin, Access-Control-Request-Headers, Access-Control-Request-Method")
		return nil
	}
	return refuse("This CORS request is not allowed. This is usually because the evalution of Origin, request method / Access-Control-Request-Method or Access-Control-Request-Headers are not whitelisted by the resource's CORS spec.",
		c.level().String())
}

func (r *corsRule) allowsHeaders(names []string) bool {
	return !slices.ContainsFunc(names, func(name string) bool {
		return !slices.ContainsFunc(r.AllowedHeader, func(pattern string) bool { return fits(strings.ToLower(pattern), name) })
	})
}

// fits compares a value with a pattern, in which one * stands for any text.
func fits(pattern, value string) bool {
	before, after, isPattern := strings.Cut(pattern, "*")
	if !isPattern {
		return pattern == value
	}
	return len(value) >= len(before)+len(after) && strings.HasPrefix(value, before) && strings.HasSuffix(value, after)
}

func getBucketCORS(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	rules := bucket.rules()
	if rules == nil {
		return fail(http.StatusNotFound, "NoSuchCORSConfiguration", "The CORS configuration does not exist", "BucketName", c.bucket)
	}
	return c.write(struct {
		XMLName  xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CORSConfiguration"`
		CORSRule []corsRule
	}{CORSRule: rules})
}

func putBucketCORS(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	type unknown []struct{}
	var sent struct {
		XMLName  xml.Name `xml:"CORSConfiguration"`
		CORSRule []struct {
			corsRule
			Unknown unknown `xml:",any"`
		}
		Unknown unknown `xml:",any"`
	}
	if _, err := c.document(&sent); err != nil {
		return err
	}
	if len(sent.CORSRule) == 0 || sent.Unknown != nil {
		return malformedXML()
	}
	rules := make([]corsRule, len(sent.CORSRule))
	for i, one := range sent.CORSRule {
		if len(one.AllowedOrigin) == 0 || len(one.AllowedMethod) == 0 || one.Unknown != nil {
			return malformedXML()
		}
		rules[i] = one.corsRule
	}
	if err := checkRules(rules); err != nil {
		return err
	}
	bucket.setRules(rules)
	c.begin(http.StatusOK)
	return nil
}

func checkRules(rules []corsRule) error {
	invalid := func(format string, values ...any) error {
		return badRequest("InvalidRequest", fmt.Sprintf(format, values...))
	}
	if len(rules) > maxRules {
		return invalid("The number of CORS rules should not exceed allowed limit of %d rules.", maxRules)
	}
	names := map[string]bool{}
	for _, rule := range rules {
		if len(rule.ID) > maxRuleID {
			return invalid("CORS rule ID exceeds the maximum length of %d characters.", maxRuleID)
		}
		if rule.ID != "" && names[rule.ID] {
			return invalid(`CORS rule ID "%s" is not unique. Each CORS rule ID must be unique.`, rule.ID)
		}
		names[rule.ID] = true
		for _, method := range rule.AllowedMethod {
			if !slices.Contains([]string{"GET", "PUT", "HEAD", "POST", "DELETE"}, method) {
				return invalid("Found unsupported HTTP method in CORS config. Unsupported method is %s", method)
			}
		}
		for _, origin := range rule.AllowedOrigin {
			if strings.Count(origin, "*") > 1 {
				return invalid(`AllowedOrigin "%s" can not have more than one wildcard.`, origin)
			}
		}
		for _, header := range rule.AllowedHeader {
			if strings.Count(header, "*") > 1 {
				return invalid(`AllowedHeader "%s" can not have more than one wildcard.`, header)
			}
		}
		for _, header := range rule.ExposeHeader {
			if strings.Contains(header, "*") {
				return invalid(`ExposeHeader "%s" contains wildcard. We currently do not support wildcard for ExposeHeader.`, header)
			}
		}
	}
	return nil
}

func deleteBucketCORS(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	bucket.setRules(nil)
	c.begin(http.StatusNoContent)
	return nil
}

func (b *bucket) rules() []corsRule {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	return b.cors
}

func (b *bucket) setRules(rules []corsRule) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	b.cors = rules
}
