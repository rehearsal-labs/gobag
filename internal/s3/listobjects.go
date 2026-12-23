package s3

import (
	"encoding/xml"
	"math"
	"strconv"
)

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
type spelling struct{ encoded bool }

func (s spelling) text(name string) text {
	if s.encoded {
		return text(encodePath(name))
	}
	return text(name)
}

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
	encoding, encoded := c.parameter("encoding-type")
	if encoded && encoding != "url" {
		return query, spelling{}, invalidArgument("Invalid Encoding Method specified in Request", "encoding-type", encoding)
	}
	if value, _ := c.parameter(limitName); value != "" {
		limit, err := strconv.Atoi(value)
		if err != nil || limit > math.MaxInt32 {
			return query, spelling{}, invalidArgument("Provided "+limitName+" not an integer or within integer range", limitName, value)
		}
		if limit < 0 {
			return query, spelling{}, invalidArgument("Argument "+limitName+" must be an integer between 0 and 2147483647", limitName, value)
		}
		query.limit = min(limit, maxPage)
	}
	return query, spelling{encoded}, nil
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
		MaxKeys: query.limit, Delimiter: spell.optional(query.delimiter, query.delimiter != ""), EncodingType: spell.name(),
		IsTruncated: found.truncated, Contents: listed(found.items, spell, true), CommonPrefixes: spell.groups(found.groups)})
}

func (s spelling) name() string {
	if s.encoded {
		return "url"
	}
	return ""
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
		Delimiter: spell.optional(query.delimiter, query.delimiter != ""), EncodingType: spell.name(), IsTruncated: found.truncated,
		Contents: listed(found.items, spell, fetchOwner == "true"), CommonPrefixes: spell.groups(found.groups)})
}
