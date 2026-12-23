package s3

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"net/http"
	"strconv"
	"strings"
)

const (
	minPart    = 5 << 20 // for every part but the last
	objectSize = "x-amz-mp-object-size"
)

func init() {
	serve("CompleteMultipartUpload", completeMultipartUpload, append([]string{"if-match", "if-none-match", checksumType, objectSize}, checksumHeaders...)...)
}

// completedPart is how a client names a part that belongs to the finished object.
type completedPart struct {
	PartNumber *int
	ETag       *string
	checksumFields
	Unknown []struct{ XMLName xml.Name } `xml:",any"`
}

// completion is what a client asks for when it completes an upload.
type completion struct {
	parts    []completedPart
	size     string // of the finished object, or empty
	checksum claim  // of the finished object, without an algorithm when the client sends none
}

func completeMultipartUpload(c *call) error {
	bucket, open, err := c.target()
	if err != nil {
		return err
	}
	allowed, err := c.writeCondition()
	if err != nil {
		return err
	}
	wanted, err := c.readCompletion(open)
	if err != nil {
		return err
	}
	parts := bucket.openParts(open)
	defer parts.release()
	written, err := wanted.assemble(open, parts)
	if err != nil {
		return err
	}
	written.Content.hold()
	if err := bucket.publish(written, open.finish(allowed, c.conditionName())); err != nil {
		written.Content.release()
		return err
	}
	c.showNewVersion(written)
	return c.write(struct {
		XMLName  xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CompleteMultipartUploadResult"`
		Location string
		Bucket   string
		Key      text
		ETag     string
		checksumFields
	}{Location: c.location(), Bucket: bucket.name, Key: text(c.key), ETag: quote(written.ETag), checksumFields: written.Checksum.fields()})
}

// readCompletion checks everything that can be checked without the parts.
func (c *call) readCompletion(open *upload) (completion, error) {
	var document struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Part    []completedPart
	}
	// The checksum headers are about the finished object, and not about this body.
	sent := c.headers.Clone()
	for _, name := range checksumHeaders {
		c.headers.Del(name)
	}
	found, err := c.document(&document)
	c.headers = sent
	wanted := completion{parts: document.Part, size: c.header(objectSize)}
	if err != nil {
		return wanted, err
	}
	if !found {
		return wanted, badRequest("InvalidRequest", "You must specify at least one part")
	}
	for _, one := range wanted.parts {
		if one.PartNumber == nil || one.ETag == nil || one.Unknown != nil {
			return wanted, malformedXML()
		}
	}
	if len(wanted.parts) == 0 {
		return wanted, malformedXML()
	}
	if size, err := strconv.ParseInt(wanted.size, 10, 64); wanted.size != "" && err != nil {
		return wanted, badRequest("InvalidRequest", "Value for x-amz-mp-object-size header is invalid: '"+wanted.size+"'")
	} else if size < 0 {
		return wanted, badRequest("InvalidRequest", "Value for x-amz-mp-object-size header is less than zero: '"+wanted.size+"'")
	}
	if wanted.checksum, err = c.claimedObjectChecksum(); err != nil {
		return wanted, err
	}
	kind, err := c.chosenKind()
	if err != nil {
		return wanted, err
	}
	expected := open.draft.Checksum
	if kind == fullObject && wanted.checksum.algorithm != nil && !wanted.checksum.isCRC() {
		return wanted, badRequest("InvalidRequest", "The algorithm type you specified in x-amz-checksum- header is invalid.")
	}
	if kind != "" && kind != expected.Kind {
		mode := expected.Kind
		if mode == "" {
			mode = "null"
		}
		return wanted, badRequest("InvalidRequest", "The upload was created using the "+mode+" checksum mode. The complete request must use the same checksum mode.")
	}
	return wanted, wanted.checkParts(open)
}

// claimedObjectChecksum returns what the client expects of the finished object. A composite value may
// end in the number of parts.
func (c *call) claimedObjectChecksum() (claim, error) {
	claimed, err := c.findClaim()
	if err != nil || claimed.algorithm == nil {
		return claimed, err
	}
	form := claimed
	form.value, _, _ = strings.Cut(claimed.value, "-")
	return claimed, form.checkForm()
}

func (w completion) checkParts(open *upload) error {
	for _, one := range w.parts {
		if *one.PartNumber < 1 {
			return invalidArgument("PartNumber must be >= 1", "PartNumber", strconv.Itoa(*one.PartNumber))
		}
		if claimed := one.checksums(); len(claimed) > 1 || len(claimed) == 1 && !claimed[0].accepts(claimed[0].value) {
			var value strings.Builder
			for _, one := range claimed {
				value.WriteString(one.name + ":" + one.value + ";")
			}
			return invalidArgument("Invalid Base64 or multiple checksums present in request", "Checksum", value.String())
		}
	}
	for i, one := range w.parts {
		if i > 0 && *one.PartNumber <= *w.parts[i-1].PartNumber {
			return badRequest("InvalidPartOrder", "The list of parts was not in ascending order. Parts must be ordered by part number.", "UploadId", open.id)
		}
	}
	return nil
}

// checksums returns every checksum that the client gives for a part.
func (p *completedPart) checksums() []claim {
	var given []claim
	for i := range algorithms {
		if value := *p.of(algorithms[i].name); value != "" {
			given = append(given, claim{&algorithms[i], value, false})
		}
	}
	return given
}

// assemble makes the finished object. Its content is the content of its parts, so that nothing is
// copied. The hold of the parts covers it until the caller takes one of its own.
func (w completion) assemble(open *upload, parts uploadedParts) (*object, error) {
	written := open.draft
	etags, values := md5.New(), []byte{}
	for i, one := range w.parts {
		kept := parts[*one.PartNumber]
		if err := one.compare(kept, open); err != nil {
			return nil, err
		}
		if isLast := i == len(w.parts)-1; !isLast && kept.Size < minPart {
			return nil, badRequest("EntityTooSmall", "Your proposed upload is smaller than the minimum allowed size", "ProposedSize", strconv.FormatInt(kept.Size, 10),
				"MinSizeAllowed", strconv.Itoa(minPart), "PartNumber", strconv.Itoa(kept.Number), "ETag", kept.ETag)
		}
		written.Parts = append(written.Parts, kept.part)
		written.Content = append(written.Content, kept.content...)
		written.Size += kept.Size
		etag, _ := hex.DecodeString(kept.ETag)
		etags.Write(etag)
		value, _ := base64.StdEncoding.DecodeString(kept.Checksum.Value)
		values = append(values, value...)
	}
	if written.Checksum.Kind == composite && written.Parts[len(w.parts)-1].Number != len(w.parts) {
		return nil, fail(http.StatusInternalServerError, "InternalError", "We encountered an internal error. Please try again. "+
			"S3 answers so when the parts of an upload with a composite checksum are not numbered 1, 2, 3 and so on.")
	}
	count := "-" + strconv.Itoa(len(w.parts))
	written.ETag = hex.EncodeToString(etags.Sum(nil)) + count
	if size := strconv.FormatInt(written.Size, 10); w.size != "" && w.size != size {
		return nil, badRequest("InvalidRequest", "The provided 'x-amz-mp-object-size' header value "+w.size+" does not match what was computed: "+size)
	}

	if written.Checksum.Algorithm == "" {
		written.Checksum = checksum{Algorithm: defaultChecksum, Kind: fullObject}
	}
	sum := findAlgorithm(written.Checksum.Algorithm).new()
	if written.Checksum.Kind == composite {
		sum.Write(values)
	} else if err := written.Content.send(sum, 0, written.Size); err != nil {
		return nil, err
	}
	value := base64.StdEncoding.EncodeToString(sum.Sum(nil))
	written.Checksum.Value = value
	if written.Checksum.Kind == composite {
		written.Checksum.Value += count
	}
	if claimed := w.checksum; claimed.algorithm != nil &&
		(claimed.name != written.Checksum.Algorithm || claimed.value != value && claimed.value != written.Checksum.Value) {
		return nil, badRequest("BadDigest", "The "+strings.ToLower(written.Checksum.Algorithm)+" you specified did not match the calculated checksum.")
	}
	return &written, nil
}

// compare checks what the client says about a part against the part that was uploaded, if there is one.
func (p *completedPart) compare(kept *uploadedPart, open *upload) error {
	expected := open.draft.Checksum
	wrong := badRequest("InvalidPart", "One or more of the specified parts could not be found.  The part may not have been uploaded, or the specified entity tag may not match the part's entity tag.",
		"UploadId", open.id, "PartNumber", strconv.Itoa(*p.PartNumber), "ETag", unquote(*p.ETag))
	if kept == nil || unquote(*p.ETag) != kept.ETag {
		return wrong
	}
	given := p.checksums()
	if expected.Kind == composite && len(given) == 0 {
		return badRequest("InvalidRequest", "The upload was created using a "+strings.ToLower(expected.Algorithm)+
			" checksum. The complete request must include the checksum for each part. It was missing for part "+strconv.Itoa(kept.Number)+" in the request.")
	}
	for _, claimed := range given {
		if expected.Algorithm != "" && claimed.name != expected.Algorithm {
			return badRequest("BadDigest", "The "+strings.ToLower(claimed.name)+" you specified for part "+strconv.Itoa(kept.Number)+" did not match what we received.")
		}
		if claimed.value != kept.Checksum.Value {
			return wrong
		}
	}
	return nil
}

// conditionName returns the header that makes the write conditional, or nothing.
func (c *call) conditionName() string {
	for _, name := range []string{"If-Match", "If-None-Match"} {
		if c.header(name) != "" {
			return name
		}
	}
	return ""
}

// finish adds to the condition of the write what an upload needs, and ends the upload once all of it
// holds. Nothing can refuse the write after its condition, so the upload ends with the write.
func (u *upload) finish(allowed condition, name string) condition {
	return func(current *object) error {
		if u.ended {
			return noSuchUpload(u.id)
		}
		if err := allowed(current); err != nil {
			return err
		}
		if name != "" && u.isOvertaken(current) {
			return fail(http.StatusConflict, "ConditionalRequestConflict", "The conditional request cannot succeed due to a conflicting operation against this resource.",
				"Condition", name, "Key", u.draft.Key)
		}
		u.end()
		return nil
	}
}

// location is the address of the finished object, as the client reaches this server. AWS encodes
// every slash of the key in it.
func (c *call) location() string {
	address := "http://" + c.request.Host + "/"
	if !strings.HasPrefix(strings.ToLower(c.request.Host), c.bucket+".localhost") {
		address += c.bucket + "/"
	}
	return address + strings.ReplaceAll(encodeName(c.key), "/", "%2F")
}
