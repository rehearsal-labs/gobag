package s3

import (
	"encoding/xml"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	tagging     = "x-amz-tagging"
	maxTagKey   = 128
	maxTagValue = 256
)

var tagCharacters = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]*$`)

// tagRules is where the tags of objects and those of buckets differ.
type tagRules struct {
	limit             int
	tooMany, reserved string
}

var (
	objectTags = tagRules{10, "Object tags cannot be greater than 10", "Your TagKey cannot be prefixed with aws:"}
	bucketTags = tagRules{50, "Bucket tag count cannot be greater than 50", "System tags cannot be added/updated by requester"}
)

func init() {
	serve("GetObjectTagging", getObjectTagging, "versionId")
	serve("PutObjectTagging", putObjectTagging, "versionId")
	serve("DeleteObjectTagging", deleteObjectTagging, "versionId")
	serve("GetBucketTagging", getBucketTagging)
	serve("PutBucketTagging", putBucketTagging)
	serve("DeleteBucketTagging", deleteBucketTagging)
	for _, name := range []string{"PutObject", "CopyObject", "CreateMultipartUpload"} {
		accept(name, tagging)
	}
	onWrite(readTags)
	onRead(showTagCount)
}

func showTagCount(c *call, found *object) {
	if len(found.Tags) > 0 {
		c.set("x-amz-tagging-count", strconv.Itoa(len(found.Tags)))
	}
}

func (r tagRules) check(tags []tag) error {
	if len(tags) > r.limit {
		return badRequest("BadRequest", r.tooMany)
	}
	invalidTag := func(message string, details ...string) error { return badRequest("InvalidTag", message, details...) }
	fits := func(value string, limit int) bool {
		return utf8.RuneCountInString(value) <= limit && tagCharacters.MatchString(value)
	}
	for i, one := range tags {
		switch {
		case strings.HasPrefix(one.Key, "aws:"):
			return invalidTag(r.reserved, "TagKey", one.Key)
		case one.Key == "" || !fits(one.Key, maxTagKey):
			return invalidTag("The TagKey you have provided is invalid", "TagKey", one.Key)
		case !fits(one.Value, maxTagValue):
			return invalidTag("The TagValue you have provided is invalid", "TagKey", one.Key, "TagValue", one.Value)
		case hasTag(tags[:i], one.Key):
			return invalidTag("Cannot provide multiple Tags with the same key", "TagKey", one.Key)
		}
	}
	return nil
}

// checkNewTags checks the tags that come with a new bucket. S3 answers two mistakes otherwise than in
// PutBucketTagging, one of them with an error of its own.
func checkNewTags(tags []tag) error {
	for i, one := range tags {
		if strings.HasPrefix(one.Key, "aws:") {
			return badRequest("InvalidTag", `User-defined tag keys can't start with "aws:". This prefix is reserved for system tags. Remove "aws:" from your tag keys and try again.`)
		}
		if hasTag(tags[:i], one.Key) {
			return fail(http.StatusInternalServerError, "InternalError", "We encountered an internal error. Please try again.")
		}
	}
	return bucketTags.check(tags)
}

func hasTag(tags []tag, key string) bool {
	return slices.ContainsFunc(tags, func(one tag) bool { return one.Key == key })
}

// readTags takes the tags that a write has in a header. A copy has those of its source, unless it
// asks for others.
func readTags(c *call, written *object) error {
	if c.operation.name == "CopyObject" && c.header(taggingDirective) != "REPLACE" {
		return nil
	}
	header := c.header(tagging)
	refused := invalidArgument("The header 'x-amz-tagging' shall be encoded as UTF-8 then URLEncoded URL query parameters without tag name duplicates.", tagging, header)
	written.Tags = nil
	for part := range strings.SplitSeq(header, "&") {
		if part == "" {
			continue
		}
		key, value, _ := strings.Cut(part, "=")
		more := strings.Contains(value, "=")
		key, keyError := url.QueryUnescape(key)
		value, valueError := url.QueryUnescape(value)
		if more || keyError != nil || valueError != nil || !utf8.ValidString(key+value) || key == "" || hasTag(written.Tags, key) {
			return refused
		}
		written.Tags = append(written.Tags, tag{key, value})
	}
	return objectTags.check(written.Tags)
}

// documentTags reads the tags in the body of a request.
func (c *call) documentTags(rules tagRules) ([]tag, error) {
	var document struct {
		XMLName xml.Name `xml:"Tagging"`
		TagSet  struct {
			Tag []struct {
				Key, Value *string
				Unknown    unknown `xml:",any"`
			}
			Unknown unknown `xml:",any"`
		}
		Unknown unknown `xml:",any"`
	}
	if err := c.configuration(&document); err != nil {
		return nil, err
	}
	if len(document.Unknown)+len(document.TagSet.Unknown) > 0 {
		return nil, malformedXML()
	}
	var tags []tag
	for _, one := range document.TagSet.Tag {
		if one.Key == nil || one.Value == nil || len(one.Unknown) > 0 {
			return nil, malformedXML()
		}
		tags = append(tags, tag{*one.Key, *one.Value})
	}
	return tags, rules.check(tags)
}

// formTags reads the field of a browser form that holds the document. S3 is less strict here: one with
// another name is a document without tags.
func formTags(field string) ([]tag, error) {
	var document struct {
		Tag []tag `xml:"TagSet>Tag"`
	}
	if err := xml.Unmarshal([]byte(field), &document); err != nil {
		return nil, malformedXML()
	}
	return document.Tag, objectTags.check(document.Tag)
}

// writeTags puts the tags in the order of their keys. S3 promises none, and answers in that of a hash
// table.
func (c *call) writeTags(tags []tag) error {
	tags = slices.SortedFunc(slices.Values(tags), func(one, other tag) int { return strings.Compare(one.Key, other.Key) })
	return c.write(struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ Tagging"`
		TagSet  struct{ Tag []tag }
	}{TagSet: struct{ Tag []tag }{tags}})
}

func getObjectTagging(c *call) error {
	found, _, err := c.find()
	if known, failed := err.(*failure); failed && len(known.details) > 0 && known.details[0] == "Key" {
		known.details[1] = c.bucket + "/" + c.key // Only this operation of S3 names the key like that.
	}
	if err != nil {
		return err
	}
	return c.writeTags(found.Tags)
}

func putObjectTagging(c *call) error {
	if _, err := c.version(); err != nil {
		return err
	}
	tags, err := c.documentTags(objectTags)
	if err != nil {
		return err
	}
	if err := c.change(always, func(changed *object) { changed.Tags = tags }); err != nil {
		return err
	}
	c.begin(http.StatusOK)
	return nil
}

func deleteObjectTagging(c *call) error {
	if err := c.change(always, func(changed *object) { changed.Tags = nil }); err != nil {
		return err
	}
	c.begin(http.StatusNoContent)
	return nil
}

func getBucketTagging(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	tags := readSetting(bucket, &bucket.tags)
	if tags == nil {
		return fail(http.StatusNotFound, "NoSuchTagSet", "The TagSet does not exist", "BucketName", bucket.name)
	}
	return c.writeTags(tags)
}

func putBucketTagging(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	tags, err := c.documentTags(bucketTags)
	if err != nil {
		return err
	}
	return c.setBucketTags(bucket, tags)
}

func deleteBucketTagging(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	return c.setBucketTags(bucket, nil)
}

func (c *call) setBucketTags(bucket *bucket, tags []tag) error {
	writeSetting(bucket, &bucket.tags, tags)
	c.begin(http.StatusNoContent)
	return nil
}
