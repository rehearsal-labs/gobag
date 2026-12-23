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
	taggingDirective  = "x-amz-tagging-directive"
)

func init() {
	serve("CopyObject", copyObject, append([]string{copySource, metadataDirective, taggingDirective, checksumChoice, "if-match", "if-none-match"}, sourceConditions...)...)
}

// readSource takes the header of a copy, which holds a bucket, a key and perhaps a version. The
// version is split off first, because an encoded question mark belongs to the key.
func (c *call) readSource() (bucket, key, version string, err error) {
	header := c.header(copySource)
	path, version, hasVersion := strings.Cut(header, "?versionId=")
	decoded, err := url.QueryUnescape(path) // A plus sign stands for a space, unlike in the path of an address.
	bucket, key, found := strings.Cut(strings.TrimPrefix(decoded, "/"), "/")
	if err != nil || !found || bucket == "" || key == "" {
		return "", "", "", invalidArgument("Invalid copy source object key", copySource, header)
	}
	if hasVersion && version == "" {
		return "", "", "", invalidArgument("Version id cannot be the empty string", "versionId", "")
	}
	if hasVersion && !isVersion(version) {
		return "", "", "", badRequest("InvalidRequest", "Invalid Request")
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
	if behind, isMarker := err.(*hidden); isMarker {
		if version != "" {
			return nil, badRequest("InvalidRequest", "The source of a copy request may not specifically refer to a delete marker by version id.")
		}
		return nil, c.hide(bucket, behind)
	}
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

// showSource names the version that a copy has read, unless that is a null version which the request
// did not ask for.
func (c *call) showSource(source *object) {
	if _, _, version, _ := c.readSource(); version != "" || source.Version != nullVersion {
		c.set("x-amz-copy-source-version-id", source.Version)
	}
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
	if tagging := c.header(taggingDirective); !slices.Contains([]string{"", "COPY", "REPLACE"}, tagging) {
		return invalidArgument("Unknown tagging directive.", taggingDirective, tagging)
	}
	copied := &object{Key: c.key}
	if directive != "REPLACE" {
		copied.Headers = map[string]string{} // Those of the source follow.
	}
	if err := c.describe(copied); err != nil {
		return err
	}
	source, err := c.openSource()
	if err != nil {
		return err
	}
	defer source.Content.release()
	if err := checkCopySize(source.Size); err != nil {
		return err
	}

	copied.Size, copied.ETag, copied.Checksum, copied.Content = source.Size, source.ETag, source.Checksum, source.Content
	if c.header(taggingDirective) != "REPLACE" {
		copied.Tags = source.Tags
	}
	if directive != "REPLACE" {
		copied.Headers, copied.Metadata = maps.Clone(source.Headers), source.Metadata
		// A redirect is never copied.
		delete(copied.Headers, websiteRedirect)
		if redirect := c.header(websiteRedirect); redirect != "" {
			copied.Headers[websiteRedirect] = redirect
		}
	}
	if from, key, version, _ := c.readSource(); from == c.bucket && key == c.key && version == "" &&
		directive != "REPLACE" && c.header("x-amz-storage-class") == "" && c.header(websiteRedirect) == "" &&
		c.header(encryptionMethod) == "" && readSetting(bucket, &bucket.encryption) == nil {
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
	c.showSource(source)
	c.showVersion(bucket, copied.Version)
	c.showEncryption()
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
	name := source.Checksum.Algorithm
	if chosen, err := c.chosenAlgorithm(); err != nil {
		return err
	} else if chosen != nil {
		name = chosen.name
	}
	if source.Parts == nil && name == source.Checksum.Algorithm {
		return nil
	}
	sums := newSums(name)
	if err := source.Content.send(sums, 0, source.Size); err != nil {
		return err
	}
	copied.ETag, copied.Checksum = hex.EncodeToString(sums.md5.Sum(nil)), sums.result()
	return nil
}
