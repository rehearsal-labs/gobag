package s3

import (
	"encoding/xml"
	"fmt"
	"maps"
	"slices"
)

func init() {
	serve("ListParts", listParts, "max-parts", "part-number-marker", "encoding-type")
	serve("ListMultipartUploads", listMultipartUploads, "delimiter", "encoding-type", "key-marker", "max-uploads", "prefix", "upload-id-marker")
}

// initiator is who started an upload.
type initiator struct{ ID, DisplayName string }

var uploader = initiator{owner, "gobag"}

type listedPart struct {
	PartNumber   int
	LastModified string
	ETag         string
	Size         int64
	checksumFields
}

// pageOfParts collects a page of parts, which are sorted by their numbers.
func pageOfParts(parts []part, after, limit int) page[part] {
	name := func(number int) string { return fmt.Sprintf("%010d", number) } // sorts as the number does
	names := make([]string, len(parts))
	for i, one := range parts {
		names[i] = name(one.Number)
	}
	return list(names, listing{after: name(after), limit: limit}, func(name string) []part {
		at, _ := slices.BinarySearch(names, name)
		return parts[at : at+1]
	})
}

// lastNumber returns the marker of the page that follows.
func lastNumber(parts []part) int {
	if len(parts) == 0 {
		return 0
	}
	return parts[len(parts)-1].Number
}

func listParts(c *call) error {
	bucket, open, err := c.target()
	if err != nil {
		return err
	}
	query, spell, err := c.readListing("max-parts")
	if err != nil {
		return err
	}
	value, _ := c.parameter("part-number-marker")
	after, err := readNumber("part-number-marker", value, 0)
	if err != nil {
		return err
	}
	if err := checkNumber("part-number-marker", after); err != nil {
		return err
	}
	parts := bucket.openParts(open)
	defer parts.release()
	found := pageOfParts(parts.sorted(), after, query.limit)
	lines := make([]listedPart, len(found.items))
	for i, one := range found.items {
		lines[i] = listedPart{one.Number, timestamp(parts[one.Number].modified), quote(one.ETag), one.Size, one.Checksum.fields()}
	}
	sum := open.draft.Checksum
	return c.write(struct {
		XMLName              xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListPartsResult"`
		Bucket               string
		Key                  text
		UploadID             string `xml:"UploadId"`
		Initiator            initiator
		Owner                listedOwner
		StorageClass         string
		ChecksumAlgorithm    string `xml:",omitempty"`
		ChecksumType         string `xml:",omitempty"`
		PartNumberMarker     int
		NextPartNumberMarker int
		MaxParts             int
		EncodingType         string `xml:",omitempty"`
		IsTruncated          bool
		Part                 []listedPart
	}{Bucket: bucket.name, Key: spell.text(c.key), UploadID: open.id, Initiator: uploader, Owner: listedOwner{owner}, StorageClass: open.draft.StorageClass,
		ChecksumAlgorithm: sum.Algorithm, ChecksumType: sum.Kind, PartNumberMarker: after, NextPartNumberMarker: lastNumber(found.items),
		MaxParts: query.limit, EncodingType: spell.encoding, IsTruncated: found.truncated, Part: lines})
}

type listedUpload struct {
	Key               text
	UploadID          string `xml:"UploadId"`
	Initiator         initiator
	Owner             listedOwner
	StorageClass      string
	Initiated         string
	ChecksumAlgorithm string `xml:",omitempty"`
	ChecksumType      string `xml:",omitempty"`
}

// openUploads collects a page of the uploads that have not ended. With an ID, it starts behind that
// upload of the key in query.after.
func (b *bucket) openUploads(query listing, id string) (page[*upload], error) {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	var marker *upload
	if query.after != "" && id != "" {
		if marker = b.issued(query.after, id); marker == nil {
			return page[*upload]{}, invalidArgument("Invalid uploadId marker", "upload-id-marker", id)
		}
		query.within = true
	}
	return list(slices.Sorted(maps.Keys(b.uploads)), query, func(key string) []*upload {
		ofKey := b.uploads[key]
		if marker != nil && key == query.after {
			ofKey = ofKey[slices.Index(ofKey, marker)+1:]
		}
		return slices.DeleteFunc(slices.Clone(ofKey), func(one *upload) bool { return one.ended })
	}), nil
}

func listMultipartUploads(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	query, spell, err := c.readListing("max-uploads")
	if err != nil {
		return err
	}
	query.after, _ = c.parameter("key-marker")
	marker, _ := c.parameter("upload-id-marker")
	if query.after == "" {
		marker = "" // It means nothing without a key.
	}
	found, err := bucket.openUploads(query, marker)
	if err != nil {
		return err
	}
	lines := make([]listedUpload, len(found.items))
	for i, one := range found.items {
		sum := one.draft.Checksum
		lines[i] = listedUpload{spell.text(one.draft.Key), one.id, uploader, listedOwner{owner}, one.draft.StorageClass, timestamp(one.draft.Modified), sum.Algorithm, sum.Kind}
	}
	var last listedUpload
	if len(lines) > 0 {
		last = lines[len(lines)-1]
	}
	return c.write(struct {
		XMLName            xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListMultipartUploadsResult"`
		Bucket             string
		KeyMarker          text
		UploadIDMarker     string `xml:"UploadIdMarker"`
		NextKeyMarker      text
		NextUploadIDMarker string `xml:"NextUploadIdMarker"`
		Delimiter          *text
		Prefix             *text
		MaxUploads         int
		EncodingType       string `xml:",omitempty"`
		IsTruncated        bool
		Upload             []listedUpload
		CommonPrefixes     []listedGroup
	}{Bucket: bucket.name, KeyMarker: spell.text(query.after), UploadIDMarker: marker, NextKeyMarker: last.Key, NextUploadIDMarker: last.UploadID,
		Delimiter: spell.optional(query.delimiter, query.delimiter != ""), Prefix: spell.optional(query.prefix, query.prefix != ""), MaxUploads: query.limit,
		EncodingType: spell.encoding, IsTruncated: found.truncated, Upload: lines, CommonPrefixes: spell.groups(found.groups)})
}
