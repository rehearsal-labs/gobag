package s3

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	metadataPrefix  = "x-amz-meta-"
	maxMetadata     = 2 << 10
	defaultType     = "binary/octet-stream"
	defaultStorage  = "STANDARD"
	websiteRedirect = "x-amz-website-redirect-location"
	maxDeletes      = 1000
)

var (
	// systemHeaders holds the headers that S3 keeps with an object and gives back.
	systemHeaders = []string{"Cache-Control", "Content-Disposition", "Content-Encoding", "Content-Language", "Content-Type", "Expires", websiteRedirect}

	// overrides holds the parameters of a read that replace such a header for this answer.
	overrides = map[string]string{
		"response-cache-control": "Cache-Control", "response-content-disposition": "Content-Disposition", "response-content-encoding": "Content-Encoding",
		"response-content-language": "Content-Language", "response-content-type": "Content-Type", "response-expires": "Expires",
	}

	storageClasses = []string{defaultStorage, "REDUCED_REDUNDANCY", "STANDARD_IA", "ONEZONE_IA", "INTELLIGENT_TIERING", "GLACIER",
		"DEEP_ARCHIVE", "OUTPOSTS", "GLACIER_IR", "SNOW", "EXPRESS_ONEZONE", "FSX_OPENZFS", "FSX_ONTAP"}
)

// Each file that adds something to an object registers how to read it from the headers of a write,
// and how to show it in the headers of a read.
var (
	fromHeaders []func(*call, *object) error
	toHeaders   []func(*call, *object)
)

func onWrite(read func(*call, *object) error) { fromHeaders = append(fromHeaders, read) }
func onRead(show func(*call, *object))        { toHeaders = append(toHeaders, show) }

func init() {
	writes := append([]string{"x-amz-storage-class"}, lowerCase(systemHeaders)...)
	serve("PutObject", putObject, append(append(writes, checksumHeaders...), "if-match", "if-none-match")...)
	accept("CopyObject", writes...)
	accept("CreateMultipartUpload", writes...)

	reads := append([]string{"versionId", "partNumber", "range", "x-amz-checksum-mode"}, readConditions...)
	for name := range overrides {
		reads = append(reads, name)
	}
	serve("GetObject", followsEncryption(getObject), reads...)
	serve("HeadObject", followsEncryption(getObject), reads...)
	serve("DeleteObject", deleteObject, "versionId", "if-match", "x-amz-if-match-last-modified-time", "x-amz-if-match-size")
	serve("DeleteObjects", deleteObjects)
	onWrite(readMetadata)
	onRead(showMetadata)
}

func lowerCase(names []string) []string {
	lower := make([]string, len(names))
	for i, name := range names {
		lower[i] = strings.ToLower(name)
	}
	return lower
}

// find returns the object that the request names, and its bucket.
func (c *call) find() (*object, *bucket, error) {
	return c.lookUp((*bucket).find)
}

func (c *call) lookUp(how func(*bucket, string, string) (*object, error)) (*object, *bucket, error) {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return nil, nil, err
	}
	version, err := c.version()
	if err != nil {
		return nil, nil, err
	}
	found, err := how(bucket, c.key, version)
	if behind, isMarker := err.(*hidden); isMarker {
		return nil, nil, c.refuseMarker(bucket, behind, version)
	}
	if err != nil {
		return nil, nil, err
	}
	c.showVersion(bucket, found.Version)
	return found, bucket, nil
}

// change edits the version that the request names, if the condition holds.
func (c *call) change(allowed condition, edit func(*object)) error {
	_, _, err := c.lookUp(func(bucket *bucket, key, version string) (*object, error) {
		return bucket.change(key, version, allowed, edit)
	})
	return err
}

// version returns the version that the request names, or nothing.
func (c *call) version() (string, error) {
	version, found := c.parameter("versionId")
	if found && version == "" {
		return "", invalidArgument("Version id cannot be the empty string", "versionId", "")
	}
	if found && !isVersion(version) {
		return "", invalidArgument("Invalid version id specified", "versionId", version)
	}
	return version, nil
}

func (c *call) describe(written *object) error {
	for _, read := range fromHeaders {
		if err := read(c, written); err != nil {
			return err
		}
	}
	// S3 names a mistake in the other headers first, and looks at the lock last.
	if err := c.checkEncryption(); err != nil {
		return err
	}
	return c.readLock(written)
}

func putObject(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	if err := c.requireLength(); err != nil {
		return err
	}
	allowed, err := c.writeCondition()
	if err != nil {
		return err
	}
	written := &object{Key: c.key}
	if err := c.describe(written); err != nil {
		return err
	}
	// A condition that fails already saves the upload. The check that counts is the one in publish.
	current, _ := bucket.find(c.key, "")
	if err := allowed(current); err != nil {
		return err
	}

	writer := &pieceWriter{pieces: &c.server.store.pieces}
	defer writer.discard()
	body, err := c.receive(writer, defaultChecksum)
	if err != nil {
		return err
	}
	if err := c.keep(bucket, written, writer, body, allowed); err != nil {
		return err
	}
	c.begin(http.StatusOK)
	return nil
}

// keep publishes an object with the body that was received, and describes it in the answer.
func (c *call) keep(bucket *bucket, written *object, writer *pieceWriter, body received, allowed condition) (err error) {
	if written.Content, err = writer.finish(); err != nil {
		return err
	}
	written.Size, written.ETag, written.Checksum = body.size, hex.EncodeToString(body.md5), body.checksum
	if err := bucket.publish(written, allowed); err != nil {
		written.Content.release()
		return err
	}
	c.showNewVersion(written)
	c.showEncryption()
	c.set("ETag", quote(written.ETag))
	c.writeChecksum(written.Checksum)
	return nil
}

// readMetadata takes the headers that S3 keeps with an object. A copy may bring its own.
func readMetadata(c *call, written *object) error {
	if to := c.header(websiteRedirect); to != "" && !slices.ContainsFunc([]string{"/", "http://", "https://"}, func(start string) bool { return strings.HasPrefix(to, start) }) {
		return badRequest("InvalidRedirectLocation", "The website redirect location must have a prefix of 'http://' or 'https://' or '/'.")
	}
	written.StorageClass = defaultStorage
	if class := c.header("x-amz-storage-class"); class != "" {
		if !slices.Contains(storageClasses, class) {
			return badRequest("InvalidStorageClass", "The storage class you specified is not valid", "StorageClassRequested", class)
		}
		written.StorageClass = class
	}
	if written.Headers != nil {
		return nil
	}
	written.Headers, written.Metadata = map[string]string{"Content-Type": defaultType}, map[string]string{}
	for _, name := range systemHeaders {
		value := c.header(name)
		if name == "Content-Encoding" && strings.Contains(value, awsChunked) {
			// It describes only how the body travelled.
			encodings := slices.DeleteFunc(contentEncodings(value), func(one string) bool { return one == awsChunked })
			value = strings.Join(encodings, ",")
		}
		if value != "" {
			written.Headers[name] = value
		}
	}
	size := 0
	for name, values := range c.headers {
		if name, isMetadata := strings.CutPrefix(strings.ToLower(name), metadataPrefix); isMetadata {
			value := decodeWord(strings.Join(values, ","))
			written.Metadata[name] = value
			size += len(name) + len(value)
		}
	}
	if size > maxMetadata {
		return badRequest("MetadataTooLarge", "Your metadata headers exceed the maximum allowed metadata size",
			"Size", strconv.Itoa(size), "MaxSizeAllowed", strconv.Itoa(maxMetadata))
	}
	return nil
}

func contentEncodings(header string) []string {
	var encodings []string
	for one := range strings.SplitSeq(header, ",") {
		if one = strings.TrimSpace(one); one != "" {
			encodings = append(encodings, one)
		}
	}
	return encodings
}

// decodeWord reads the form in which mail headers, and so HTTP headers, carry other characters.
func decodeWord(value string) string {
	if !utf8.ValidString(value) {
		characters := make([]rune, len(value))
		for i := range len(value) {
			characters[i] = rune(value[i]) // Latin-1
		}
		value = string(characters)
	}
	decoded, err := new(mime.WordDecoder).DecodeHeader(value)
	if err != nil {
		return value
	}
	return decoded
}

// encodeWord writes a value of the user's metadata as S3 does: as it is while it is plain ASCII, or
// in one of the two forms of RFC 2047.
func encodeWord(value string) string {
	plain, printable := true, true
	for _, one := range value {
		plain = plain && (one >= ' ' && one < 0x7f || one == '\t')
		printable = printable && !unicode.In(one, unicode.C) && one != utf8.RuneError
	}
	if plain {
		return value
	}
	if !printable {
		return "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
	}
	var encoded strings.Builder
	for i := range len(value) {
		switch one := value[i]; {
		case one == ' ':
			encoded.WriteByte('_')
		case one < ' ' || one >= 0x7f || one == '_' || one == '=' || one == '?':
			fmt.Fprintf(&encoded, "=%02X", one)
		default:
			encoded.WriteByte(one)
		}
	}
	return "=?UTF-8?Q?" + encoded.String() + "?="
}

func showMetadata(c *call, found *object) {
	c.set("ETag", quote(found.ETag))
	c.set("Last-Modified", httpDate(found.Modified))
	c.set("Accept-Ranges", "bytes")
	if found.StorageClass != defaultStorage {
		c.set("x-amz-storage-class", found.StorageClass)
	}
	for name, value := range found.Headers {
		c.set(name, value)
	}
	for name, value := range found.Metadata {
		c.set(metadataPrefix+name, encodeWord(value))
	}
}

// getObject also serves HeadObject, whose answer has the same headers.
func getObject(c *call) error {
	number, err := c.partNumber()
	if err != nil {
		return err
	}
	if number > 0 && c.header("Range") != "" {
		return badRequest("InvalidRequest", "Cannot specify both Range header and partNumber query parameter")
	}
	found, _, err := c.lookUp((*bucket).open)
	if err != nil {
		return err
	}
	defer found.Content.release()
	if err := c.checkRead(found, ""); err != nil {
		return err
	}
	isHead := c.request.Method == http.MethodHead
	if !isHead && found.isArchived() {
		return fail(http.StatusForbidden, "InvalidObjectState", "The operation is not valid for the object's storage class", "StorageClass", found.StorageClass)
	}
	wanted, err := found.stretch(number, c.header("Range"))
	if err != nil {
		return err
	}
	replaced, err := c.readOverrides()
	if err != nil {
		return err
	}
	for _, show := range toHeaders {
		show(c, found)
	}
	for name, value := range replaced {
		c.set(name, value)
	}
	if strings.EqualFold(c.header("x-amz-checksum-mode"), "ENABLED") {
		c.writeChecksum(wanted.checksum)
	}
	c.showPartCount(found)
	c.set("Content-Length", strconv.FormatInt(wanted.length, 10))
	status := http.StatusOK
	if wanted.partial {
		status = http.StatusPartialContent
		c.set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", wanted.from, wanted.from+wanted.length-1, found.Size))
	}
	c.begin(status)
	if isHead {
		return nil
	}
	return found.Content.send(c.answer, wanted.from, wanted.length)
}

// showPartCount answers a read that names a part. An object that did not come in parts has no count.
func (c *call) showPartCount(found *object) {
	if _, given := c.parameter("partNumber"); given && found.Parts != nil {
		c.set("x-amz-mp-parts-count", strconv.Itoa(len(found.Parts)))
	}
}

// stretch is what one read returns of an object.
type stretch struct {
	from, length int64
	partial      bool     // The answer names the bytes, even when they are all of the object.
	checksum     checksum // is empty when S3 knows none for exactly these bytes
}

// stretch returns what the number of a part or a Range header asks for. The number is 0 when the
// read names no part.
func (o *object) stretch(number int, header string) (stretch, error) {
	if number > 0 {
		return o.partStretch(number)
	}
	from, length, partial, err := readRange(header, o.Size)
	wanted := stretch{from: from, length: length, partial: partial}
	if length == o.Size {
		wanted.checksum = o.Checksum
	}
	return wanted, err
}

// partStretch counts the parts from 1, whatever numbers they had in the upload. An object that did
// not come in parts is its own first part.
func (o *object) partStretch(number int) (stretch, error) {
	if count := max(len(o.Parts), 1); number > count {
		return stretch{}, fail(http.StatusRequestedRangeNotSatisfiable, "InvalidPartNumber", "The requested partnumber is not satisfiable",
			"PartNumberRequested", strconv.Itoa(number), "ActualPartCount", strconv.Itoa(count))
	}
	wanted := stretch{length: o.Size, partial: o.Size > 0, checksum: o.Checksum}
	if o.Parts == nil {
		return wanted, nil
	}
	for _, before := range o.Parts[:number-1] {
		wanted.from += before.Size
	}
	one := o.Parts[number-1]
	wanted.length = one.Size
	wanted.partial = one.Size > 0
	switch {
	case o.Checksum.Kind == composite:
		wanted.checksum = checksum{one.Checksum.Algorithm, composite, one.Checksum.Value}
	case len(o.Parts) > 1:
		wanted.checksum = checksum{}
	}
	return wanted, nil
}

// readOverrides returns the headers that the query replaces in this answer.
func (c *call) readOverrides() (map[string]string, error) {
	replaced := map[string]string{}
	for name, header := range overrides {
		value, given := c.parameter(name)
		if !given {
			continue
		}
		if strings.ContainsFunc(value, func(one rune) bool { return one > unicode.MaxLatin1 }) {
			return nil, invalidArgument("Header value cannot be represented using ISO-8859-1.", name, value)
		}
		replaced[header] = value
	}
	if len(replaced) > 0 && c.signature.accessKey == "" {
		return nil, badRequest("InvalidRequest", "Request specific response headers cannot be used for anonymous GET requests.")
	}
	return replaced, nil
}

// isArchived reports whether the object must be restored before it can be read.
func (o *object) isArchived() bool {
	return o.StorageClass == "GLACIER" || o.StorageClass == "DEEP_ARCHIVE"
}

// readRange returns the bytes that a Range header asks for. S3 takes a single range, and answers a
// header it cannot read with the whole object.
func readRange(header string, size int64) (from, length int64, partial bool, err error) {
	first, last, found := strings.Cut(strings.TrimPrefix(header, "bytes="), "-")
	if !strings.HasPrefix(header, "bytes=") || !found {
		return 0, size, false, nil
	}
	unsatisfiable := func() (int64, int64, bool, error) {
		return 0, 0, false, fail(http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested range is not satisfiable",
			"RangeRequested", header, "ActualObjectSize", strconv.FormatInt(size, 10))
	}
	end, endError := strconv.ParseUint(last, 10, 63)
	if first == "" {
		if endError != nil {
			return 0, size, false, nil
		}
		length = min(int64(end), size)
		if length == 0 {
			return unsatisfiable()
		}
		return size - length, length, true, nil
	}
	start, startError := strconv.ParseUint(first, 10, 63)
	if startError != nil || last != "" && (endError != nil || end < start) {
		return 0, size, false, nil
	}
	if int64(start) >= size {
		return unsatisfiable()
	}
	if last == "" || int64(end) >= size {
		end = uint64(size - 1)
	}
	return int64(start), int64(end-start) + 1, true, nil
}

func deleteObject(c *call) error {
	for _, name := range []string{"x-amz-if-match-last-modified-time", "x-amz-if-match-size"} {
		if c.header(name) != "" {
			return unimplementedHeader(name)
		}
	}
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	version, err := c.version()
	if err != nil {
		return err
	}
	if err := c.checkBypass(bucket); err != nil {
		return err
	}
	allowed, match := always, c.header("If-Match")
	switch {
	case match != "" && version != "":
		return unimplementedHeader("If-Match")
	case match != "":
		allowed = ifMatch(match, c.key)
	case version != "":
		allowed = c.ifUnlocked()
	}
	affected, err := bucket.remove(c.key, version, allowed)
	if err != nil {
		return err
	}
	if affected != nil {
		version = affected.Version
	}
	c.showVersion(bucket, version)
	if affected != nil && affected.DeleteMarker {
		c.set(deleteMarker, "true")
	}
	c.begin(http.StatusNoContent)
	return nil
}

type deletedKey struct {
	Key                   text
	VersionID             string `xml:"VersionId,omitempty"`
	DeleteMarker          bool   `xml:",omitempty"`
	DeleteMarkerVersionID string `xml:"DeleteMarkerVersionId,omitempty"`
}

type undeletedKey struct {
	Key       text
	VersionID string `xml:"VersionId,omitempty"`
	Code      string
	Message   string
}

func deleteObjects(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	if err := c.checkBypass(bucket); err != nil {
		return err
	}
	var wanted struct {
		XMLName xml.Name `xml:"Delete"`
		Quiet   string
		Object  []struct {
			Key, ETag              string
			VersionID              string `xml:"VersionId"`
			LastModifiedTime, Size *string
		}
	}
	if claimed, err := c.claimedChecksum(); err != nil {
		return err
	} else if claimed.algorithm == nil && c.header("Content-MD5") == "" {
		return badRequest("InvalidRequest", "Missing required header for this request: Content-MD5")
	}
	if found, err := c.document(&wanted); err != nil {
		return err
	} else if !found || len(wanted.Object) == 0 || len(wanted.Object) > maxDeletes {
		return malformedXML()
	}
	answer := struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ DeleteResult"`
		Deleted []deletedKey
		Error   []undeletedKey
	}{}
	for _, one := range wanted.Object {
		if one.Key == "" {
			return malformedXML()
		}
		if err := checkKey(one.Key); err != nil {
			return err
		}
		if one.LastModifiedTime != nil || one.Size != nil {
			return unsupported("LastModifiedTime and Size in DeleteObjects")
		}
	}
	for _, one := range wanted.Object {
		affected, err := c.deleteOne(bucket, one.Key, one.VersionID, one.ETag)
		if known, failed := err.(*failure); failed {
			answer.Error = append(answer.Error, undeletedKey{text(one.Key), one.VersionID, known.code, known.message})
		} else if wanted.Quiet != "true" {
			deleted := deletedKey{Key: text(one.Key), VersionID: one.VersionID}
			if affected != nil && affected.DeleteMarker {
				deleted.DeleteMarker, deleted.DeleteMarkerVersionID = true, affected.Version
			}
			answer.Deleted = append(answer.Deleted, deleted)
		}
	}
	return c.write(answer)
}

// deleteOne deletes one of the objects in a list.
func (c *call) deleteOne(bucket *bucket, key, version, etag string) (*object, error) {
	allowed := always
	switch {
	case version != "" && c.signature.accessKey == "":
		return nil, accessDenied()
	case version != "" && !isVersion(version):
		return nil, noSuchVersion(key, version)
	case version != "" && etag != "":
		return nil, fail(http.StatusNotImplemented, "NotImplemented", "A form field you provided implies functionality that is not implemented")
	case etag != "":
		allowed = ifMatch(etag, key)
	case version != "":
		allowed = c.ifUnlocked()
	}
	return bucket.remove(key, version, allowed)
}
