package s3

import (
	"encoding/hex"
	"encoding/xml"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const (
	copySource        = "x-amz-copy-source"
	metadataDirective = "x-amz-metadata-directive"
	checksumChoice    = "x-amz-checksum-algorithm"
)

func init() {
	serve("CopyObject", copyObject, append([]string{copySource, metadataDirective, checksumChoice, "if-match", "if-none-match"}, sourceConditions...)...)
}

// readSource takes the header of a copy, which holds a bucket, a key and perhaps a version. The
// version is split off first, because an encoded question mark belongs to the key.
func (c *call) readSource() (bucket, key, version string, err error) {
	header := c.header(copySource)
	path, version, hasVersion := strings.Cut(header, "?versionId=")
	decoded, err := url.PathUnescape(path)
	bucket, key, found := strings.Cut(strings.TrimPrefix(decoded, "/"), "/")
	if err != nil || !found || bucket == "" || key == "" {
		return "", "", "", invalidArgument("Invalid copy source object key", copySource, header)
	}
	if hasVersion && version == "" {
		return "", "", "", invalidArgument("Version id cannot be the empty string", "versionId", "")
	}
	return bucket, key, version, nil
}

// openSource returns the object that a copy reads, once it meets the conditions. The caller must
// release its content.
func (c *call) openSource() (*object, error) {
	name, key, version, err := c.readSource()
	if err != nil {
		return nil, err
	}
	bucket, err := c.server.store.bucket(name)
	if err != nil {
		return nil, err
	}
	source, err := bucket.open(key, version)
	if err != nil {
		return nil, err
	}
	err = c.checkRead(source, sourcePrefix)
	if err == nil && source.isArchived() {
		err = fail(http.StatusForbidden, "InvalidObjectState", "Operation is not valid for the source object's storage class", "StorageClass", source.StorageClass)
	}
	if err != nil {
		source.Content.release()
		return nil, err
	}
	return source, nil
}

func copyObject(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	allowed, err := c.writeCondition()
	if err != nil {
		return err
	}
	directive := c.header(metadataDirective)
	if !slices.Contains([]string{"", "COPY", "REPLACE"}, directive) {
		return invalidArgument("Unknown metadata directive.", metadataDirective, directive)
	}
	source, err := c.openSource()
	if err != nil {
		return err
	}
	defer source.Content.release()

	copied := &object{Key: c.key, Size: source.Size, ETag: source.ETag, Checksum: source.Checksum, Tags: source.Tags, Content: source.Content}
	if directive != "REPLACE" {
		copied.Headers, copied.Metadata = maps.Clone(source.Headers), source.Metadata
		// A redirect is never copied.
		delete(copied.Headers, websiteRedirect)
		if redirect := c.header(websiteRedirect); redirect != "" {
			copied.Headers[websiteRedirect] = redirect
		}
	}
	if err := c.describe(copied); err != nil {
		return err
	}
	if from, key, version, _ := c.readSource(); from == c.bucket && key == c.key && version == "" &&
		directive != "REPLACE" && c.header("x-amz-storage-class") == "" && c.header(websiteRedirect) == "" {
		return badRequest("InvalidRequest", "This copy request is illegal because it is trying to copy an object to itself without changing the object's metadata, storage class, website redirect location or encryption attributes.")
	}
	if err := c.sumAgain(copied, source); err != nil {
		return err
	}

	copied.Content.hold()
	if err := bucket.publish(copied, allowed); err != nil {
		copied.Content.release()
		return err
	}
	return c.write(struct {
		XMLName      xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyObjectResult"`
		LastModified string
		ETag         string
		checksumFields
	}{LastModified: timestamp(copied.Modified), ETag: quote(copied.ETag), checksumFields: copied.Checksum.fields()})
}

// sumAgain computes the ETag and the checksum of a copy where the source's do not fit: a copy is one
// piece even when its source came in parts, and the client can choose another checksum.
func (c *call) sumAgain(copied, source *object) error {
	chosen := c.header(checksumChoice)
	if chosen != "" && findAlgorithm(chosen) == nil {
		return badRequest("InvalidRequest", "Checksum algorithm provided is unsupported. Please try again with any of the valid types: [CRC32, CRC32C, CRC64NVME, SHA1, SHA256]")
	}
	if source.Parts == nil && (chosen == "" || strings.EqualFold(chosen, source.Checksum.Algorithm)) {
		return nil
	}
	if chosen == "" {
		chosen = source.Checksum.Algorithm
	}
	sums := newSums(chosen)
	if err := source.Content.send(sums, 0, source.Size); err != nil {
		return err
	}
	copied.ETag, copied.Checksum = hex.EncodeToString(sums.md5.Sum(nil)), sums.result()
	return nil
}
