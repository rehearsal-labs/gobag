package s3

import (
	"encoding/xml"
	"strconv"
	"strings"
)

// optionalAttributes asks for the state of objects that are being restored from an archive. There are
// none here, so that the lines of a listing stay as they are.
const optionalAttributes = "x-amz-optional-object-attributes"

func init() {
	serve("ListObjects", listObjects, "delimiter", "encoding-type", "marker", "max-keys", "prefix")
	serve("ListObjectsV2", listObjectsV2, "continuation-token", "delimiter", "encoding-type", "fetch-owner", "max-keys", "prefix", "start-after")
}

type listedObject struct {
	Key               text
	LastModified      string
	ETag              string
	ChecksumAlgorithm string `xml:",omitempty"`
	ChecksumType      string `xml:",omitempty"`
	Size              int64
	Owner             *listedOwner
	StorageClass      string
}

type listedOwner struct{ ID string }

type listedGroup struct{ Prefix text }

// spelling writes the names of a listing as the client asked for them.
type spelling struct{ encoding string } // empty, or url as the client wrote it

func (s spelling) text(name string) text {
	if s.encoding != "" {
		return text(encodeName(name))
	}
	return text(name)
}

// encodeName spells a key as AWS does outside of signatures.
func encodeName(key string) string { return strings.ReplaceAll(encodePath(key), "%20", "+") }

// optional is for what an answer has only when the request had it.
func (s spelling) optional(name string, given bool) *text {
	if !given {
		return nil
	}
	spelled := s.text(name)
	return &spelled
}

func (s spelling) groups(groups []string) []listedGroup {
	listed := make([]listedGroup, len(groups))
	for i, group := range groups {
		listed[i] = listedGroup{s.text(group)}
	}
	return listed
}

// readListing reads what the listings of keys have in common.
func (c *call) readListing(limitName string) (listing, spelling, error) {
	query := listing{limit: maxPage}
	query.prefix, _ = c.parameter("prefix")
	query.delimiter, _ = c.parameter("delimiter")
	value, _ := c.parameter(limitName)
	limit, err := readNumber(limitName, value, maxPage)
	if err != nil {
		return query, spelling{}, err
	}
	encoding, encoded := c.parameter("encoding-type")
	if encoded && !strings.EqualFold(encoding, "url") {
		return query, spelling{}, invalidArgument("Invalid Encoding Method specified in Request", "encoding-type", encoding)
	}
	if err := c.checkLimit(limitName, limit); err != nil {
		return query, spelling{}, err
	}
	if wanted := c.header(optionalAttributes); wanted != "" && wanted != "RestoreStatus" {
		return query, spelling{}, invalidArgument("Invalid attribute name specified.", optionalAttributes, wanted)
	}
	query.limit = min(limit, maxPage)
	return query, spelling{encoding}, nil
}

// readNumber reads the limit or the marker of a listing, which is absent when the client gives none.
func readNumber(name, value string, absent int) (int, error) {
	if value == "" {
		return absent, nil
	}
	number, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		return 0, invalidArgument("Provided "+name+" not an integer or within integer range", name, value)
	}
	return int(number), nil
}

func checkNumber(name string, number int) error {
	if number < 0 {
		return invalidArgument("Argument "+name+" must be an integer between 0 and 2147483647", name, strconv.Itoa(number))
	}
	return nil
}

// checkLimit refuses a negative limit in the words of S3, which are not the same for every listing.
func (c *call) checkLimit(name string, limit int) error {
	if limit < 0 && c.operation.name == "ListObjectVersions" {
		return badRequest("InvalidArgument", name+" cannot be negative", "ArgumentName", name)
	}
	if name == "max-keys" {
		name = "maxKeys"
	}
	return checkNumber(name, limit)
}

// currentObjects collects a page of the objects that a read without a version would find.
func (b *bucket) currentObjects(query listing) page[*object] {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	return list(b.keys, query, func(key string) []*object {
		if found := current(b.versions[key]); found != nil {
			return []*object{found}
		}
		return nil
	})
}

func listed(objects []*object, spell spelling, withOwner bool) []listedObject {
	lines := make([]listedObject, len(objects))
	for i, one := range objects {
		lines[i] = listedObject{Key: spell.text(one.Key), LastModified: timestamp(one.Modified), ETag: quote(one.ETag),
			ChecksumAlgorithm: one.Checksum.Algorithm, ChecksumType: one.Checksum.Kind, Size: one.Size, StorageClass: one.StorageClass}
		if withOwner {
			lines[i].Owner = &listedOwner{owner}
		}
	}
	return lines
}

func listObjects(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	query, spell, err := c.readListing("max-keys")
	if err != nil {
		return err
	}
	query.after, _ = c.parameter("marker")
	found := bucket.currentObjects(query)
	// Without a delimiter, the last key of the page is the marker of the next one. The prefix stays as
	// it is: botocore, which always asks for encoded names, decodes the others here but not this one.
	hasNext := found.truncated && query.delimiter != ""
	return c.write(struct {
		XMLName        xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
		Name           string
		Prefix         text
		Marker         text
		NextMarker     *text
		MaxKeys        int
		Delimiter      *text
		EncodingType   string `xml:",omitempty"`
		IsTruncated    bool
		Contents       []listedObject
		CommonPrefixes []listedGroup
	}{Name: bucket.name, Prefix: text(query.prefix), Marker: spell.text(query.after), NextMarker: spell.optional(found.last, hasNext),
		MaxKeys: query.limit, Delimiter: spell.optional(query.delimiter, query.delimiter != ""), EncodingType: spell.encoding,
		IsTruncated: found.truncated, Contents: listed(found.items, spell, true), CommonPrefixes: spell.groups(found.groups)})
}

func listObjectsV2(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	query, spell, err := c.readListing("max-keys")
	if err != nil {
		return err
	}
	start, _ := c.parameter("start-after")
	query.after = start
	token, continued := c.parameter("continuation-token")
	if continued {
		// The first page has started behind start-after already.
		if query.after, err = readToken(token); err != nil {
			return err
		}
	}
	found := bucket.currentObjects(query)
	next := ""
	if found.truncated {
		next = newToken(found.last)
	}
	fetchOwner, _ := c.parameter("fetch-owner")
	return c.write(struct {
		XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
		Name                  string
		Prefix                text
		StartAfter            *text
		ContinuationToken     string `xml:",omitempty"`
		NextContinuationToken string `xml:",omitempty"`
		KeyCount              int
		MaxKeys               int
		Delimiter             *text
		EncodingType          string `xml:",omitempty"`
		IsTruncated           bool
		Contents              []listedObject
		CommonPrefixes        []listedGroup
	}{Name: bucket.name, Prefix: spell.text(query.prefix), StartAfter: spell.optional(start, start != "" && !continued),
		ContinuationToken: token, NextContinuationToken: next, KeyCount: len(found.items) + len(found.groups), MaxKeys: query.limit,
		Delimiter: spell.optional(query.delimiter, query.delimiter != ""), EncodingType: spell.encoding, IsTruncated: found.truncated,
		Contents: listed(found.items, spell, fetchOwner == "true"), CommonPrefixes: spell.groups(found.groups)})
}
