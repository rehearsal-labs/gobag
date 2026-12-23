package s3

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"net/http"
	"slices"
)

const (
	versioningEnabled   = "Enabled"
	versioningSuspended = "Suspended"

	versionID    = "x-amz-version-id"
	deleteMarker = "x-amz-delete-marker"
)

func init() {
	serve("GetBucketVersioning", getBucketVersioning)
	serve("PutBucketVersioning", putBucketVersioning)
	serve("ListObjectVersions", listObjectVersions, "delimiter", "encoding-type", "key-marker", "max-keys", "prefix", "version-id-marker")
}

// versioning is what a bucket does with the versions of its keys.
type versioning struct {
	Status    string `xml:",omitempty"` // Enabled, Suspended, or empty in a bucket that never had it
	MFADelete string `xml:"MfaDelete,omitempty"`
}

func getBucketVersioning(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	return c.write(struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ VersioningConfiguration"`
		versioning
	}{versioning: bucket.state()})
}

func (b *bucket) state() versioning {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	return b.versioning
}

func putBucketVersioning(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	var wanted struct {
		XMLName xml.Name `xml:"VersioningConfiguration"`
		versioning
	}
	if err := c.configuration(&wanted); err != nil {
		return err
	}
	switch {
	case !slices.Contains([]string{"", versioningEnabled, versioningSuspended}, wanted.Status),
		!slices.Contains([]string{"", "Enabled", "Disabled"}, wanted.MFADelete):
		return malformedXML()
	case wanted.Status == "":
		return badRequest("IllegalVersioningConfigurationException", "The Versioning element must be specified")
	case wanted.MFADelete == "Enabled":
		// This is AWS's answer to a request without the code of a device, and nobody has a device here.
		return fail(http.StatusForbidden, "AccessDenied", "Mfa Authentication must be used for this request")
	}
	if err := bucket.setVersioning(wanted.versioning); err != nil {
		return err
	}
	c.begin(http.StatusOK)
	return nil
}

func (b *bucket) setVersioning(wanted versioning) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if b.locks != nil && wanted.Status != versioningEnabled {
		return fail(http.StatusConflict, "InvalidBucketState", "An Object Lock configuration is present on this bucket, so the versioning state cannot be changed.")
	}
	b.versioning = wanted
	return nil
}

// versionIDs is base64 with the characters of the version ids on AWS.
var versionIDs = base64.NewEncoding("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._")

// newVersion returns an id of 32 characters. It holds the place of the version among all writes, so
// that a listing can go on behind a version that is gone, and a sum, because S3 tells the id of such
// a version from one that it never gave out.
func newVersion(order int64) string {
	place := binary.BigEndian.AppendUint64(nil, uint64(order))
	sum := sha256.Sum256(place)
	return versionIDs.EncodeToString(append(sum[:16], place...))
}

func readVersion(version string) (order int64, known bool) {
	id, err := versionIDs.DecodeString(version)
	if err != nil || len(id) != 24 {
		return 0, false
	}
	sum := sha256.Sum256(id[16:])
	return int64(binary.BigEndian.Uint64(id[16:])), bytes.Equal(sum[:16], id[:16])
}

func isVersion(version string) bool {
	_, known := readVersion(version)
	return known || version == nullVersion
}

// showVersion names the version that a request has read or changed. A bucket that never had
// versioning does not speak of versions.
func (c *call) showVersion(bucket *bucket, version string) {
	if bucket.state().Status != "" {
		c.set(versionID, version)
	}
}

// showNewVersion names the version that an upload makes. Unlike a copy, an upload does not say that it
// makes a null version.
func (c *call) showNewVersion(written *object) {
	if written.Version != nullVersion {
		c.set(versionID, written.Version)
	}
}

// hiding holds the operations from which S3 hides that the current version is a delete marker.
var hiding = []string{"GetObject", "HeadObject", "GetObjectAcl", "GetObjectAttributes"}

// refuseMarker answers a request that has found a delete marker.
func (c *call) refuseMarker(bucket *bucket, behind *hidden, version string) error {
	missing := c.hide(bucket, behind)
	if version == "" && slices.Contains(hiding, c.operation.name) {
		return missing
	}
	c.set("Allow", http.MethodDelete)
	return fail(http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource.",
		"Method", c.request.Method, "ResourceType", "DeleteMarker")
}

// hide answers that there is no such key, and names the delete marker in the headers.
func (c *call) hide(bucket *bucket, behind *hidden) error {
	c.showVersion(bucket, behind.marker.Version)
	c.set(deleteMarker, "true")
	return behind
}

// listedVersion is an element named Version or DeleteMarker. The second has no body to describe.
type listedVersion struct {
	XMLName           xml.Name
	Key               text
	VersionID         string `xml:"VersionId"`
	IsLatest          bool
	LastModified      string
	ETag              string `xml:",omitempty"`
	ChecksumAlgorithm string `xml:",omitempty"`
	ChecksumType      string `xml:",omitempty"`
	Size              *int64
	Owner             listedOwner
	StorageClass      string `xml:",omitempty"`
}

type placedVersion struct {
	*object
	latest bool
}

func (p placedVersion) listed(spell spelling) listedVersion {
	line := listedVersion{Key: spell.text(p.Key), VersionID: p.Version, IsLatest: p.latest, LastModified: timestamp(p.Modified), Owner: listedOwner{owner}}
	if p.DeleteMarker {
		line.XMLName.Local = "DeleteMarker"
		return line
	}
	line.XMLName.Local = "Version"
	line.ETag, line.Size, line.StorageClass = quote(p.ETag), &p.Size, p.StorageClass
	line.ChecksumAlgorithm, line.ChecksumType = p.Checksum.Algorithm, p.Checksum.Kind
	return line
}

// allVersions collects a page of the versions and delete markers. The first key goes on behind the
// marker, if there is one.
func (b *bucket) allVersions(query listing, marker string) page[placedVersion] {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	return list(b.keys, query, func(key string) []placedVersion {
		versions := b.versions[key]
		placed := make([]placedVersion, len(versions))
		for i, one := range versions {
			placed[i] = placedVersion{one, i == 0}
		}
		if key == query.after && query.within {
			return placed[behindMarker(versions, marker):]
		}
		return placed
	})
}

// behindMarker returns the place where a page goes on. The version in the marker may be gone. When
// that is a null version its place is unknown, and nothing comes behind it.
func behindMarker(versions []*object, marker string) int {
	if marker != nullVersion {
		order, _ := readVersion(marker)
		return behind(versions, order)
	}
	if at := indexVersion(versions, nullVersion); at >= 0 {
		return at + 1
	}
	return len(versions)
}

func listObjectVersions(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	query, spell, err := c.readListing("max-keys")
	if err != nil {
		return err
	}
	query.after, _ = c.parameter("key-marker")
	marker, within := c.parameter("version-id-marker")
	switch {
	case within && query.after == "":
		return invalidArgument("A version-id marker cannot be specified without a key marker.", "version-id-marker", marker)
	case within && marker == "":
		return invalidArgument("A version-id marker cannot be empty.", "version-id-marker", marker)
	case within && !isVersion(marker):
		return invalidArgument("Invalid version id specified", "version-id-marker", marker)
	}
	query.within = within
	found := bucket.allVersions(query, marker)
	lines := make([]listedVersion, len(found.items))
	for i, one := range found.items {
		lines[i] = one.listed(spell)
	}
	// A page that ends with a group goes on behind all of its versions.
	nextVersion := ""
	if last := len(lines) - 1; found.truncated && last >= 0 && found.items[last].Key == found.last {
		nextVersion = found.items[last].Version
	}
	return c.write(struct {
		XMLName             xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListVersionsResult"`
		Name                string
		Prefix              text
		KeyMarker           text
		VersionIDMarker     string `xml:"VersionIdMarker"`
		NextKeyMarker       *text
		NextVersionIDMarker string `xml:"NextVersionIdMarker,omitempty"`
		MaxKeys             int
		Delimiter           *text
		EncodingType        string `xml:",omitempty"`
		IsTruncated         bool
		Versions            []listedVersion
		CommonPrefixes      []listedGroup
	}{Name: bucket.name, Prefix: spell.text(query.prefix), KeyMarker: spell.text(query.after), VersionIDMarker: marker,
		NextKeyMarker: spell.optional(found.last, found.truncated), NextVersionIDMarker: nextVersion, MaxKeys: query.limit,
		Delimiter: spell.optional(query.delimiter, query.delimiter != ""), EncodingType: spell.encoding, IsTruncated: found.truncated,
		Versions: lines, CommonPrefixes: spell.groups(found.groups)})
}
