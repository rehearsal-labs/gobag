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

	reads := append([]string{"versionId", "range", "x-amz-checksum-mode"}, readConditions...)
	for name := range overrides {
		reads = append(reads, name)
	}
	serve("GetObject", getObject, reads...)
	serve("HeadObject", getObject, reads...)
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
	return found, bucket, err
}

// version returns the version that the request names, or nothing.
func (c *call) version() (string, error) {
	version, found := c.parameter("versionId")
	if found && version == "" {
		return "", invalidArgument("Version id cannot be the empty string", "versionId", "")
	}
	return version, nil
}

func (c *call) describe(written *object) error {
	for _, read := range fromHeaders {
		if err := read(c, written); err != nil {
			return err
		}
	}
	return nil
}

func putObject(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	if _, found := c.request.Header["Content-Length"]; !found && c.request.ContentLength == 0 {
		return missingLength()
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
	if written.Content, err = writer.finish(); err != nil {
		return err
	}
	written.Size, written.ETag, written.Checksum = body.size, hex.EncodeToString(body.md5), body.checksum
	if err := bucket.publish(written, allowed); err != nil {
		written.Content.release()
		return err
	}
	c.set("ETag", quote(written.ETag))
	c.writeChecksum(written.Checksum)
	c.begin(http.StatusOK)
	return nil
}

// readMetadata takes the headers that S3 keeps with an object. A copy may bring its own.
func readMetadata(c *call, written *object) error {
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
		if name == "Content-Encoding" {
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
	from, length, partial, err := readRange(c.header("Range"), found.Size)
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
	if length == found.Size && strings.EqualFold(c.header("x-amz-checksum-mode"), "ENABLED") {
		c.writeChecksum(found.Checksum)
	}
	c.set("Content-Length", strconv.FormatInt(length, 10))
	status := http.StatusOK
	if partial {
		status = http.StatusPartialContent
		c.set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, from+length-1, found.Size))
	}
	c.begin(status)
	if isHead {
		return nil
	}
	return found.Content.send(c.answer, from, length)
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
	if err := bucket.remove(c.key, version, deleteCondition(c.header("If-Match"))); err != nil {
		return err
	}
	c.begin(http.StatusNoContent)
	return nil
}

func deleteCondition(etag string) condition {
	if etag == "" {
		return always
	}
	return func(current *object) error { return ifMatch(etag, current) }
}

type deletedKey struct {
	Key       text
	VersionID string `xml:"VersionId,omitempty"`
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
	var wanted struct {
		XMLName xml.Name `xml:"Delete"`
		Quiet   bool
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
		if one.LastModifiedTime != nil || one.Size != nil {
			return unsupported("LastModifiedTime and Size in DeleteObjects")
		}
	}
	for _, one := range wanted.Object {
		err := bucket.remove(one.Key, one.VersionID, deleteCondition(one.ETag))
		if one.VersionID != "" && one.VersionID != nullVersion {
			err = noSuchVersion(one.Key, one.VersionID)
		}
		if known, failed := err.(*failure); failed {
			answer.Error = append(answer.Error, undeletedKey{text(one.Key), one.VersionID, known.code, known.message})
		} else if !wanted.Quiet {
			answer.Deleted = append(answer.Deleted, deletedKey{text(one.Key), one.VersionID})
		}
	}
	return c.write(answer)
}
