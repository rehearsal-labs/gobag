package s3

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	maxPartNumber   = 10000
	copySourceRange = "x-amz-copy-source-range"
)

func init() {
	serve("CreateMultipartUpload", createMultipartUpload, checksumChoice, checksumType)
	serve("UploadPart", followsEncryption(uploadPart), checksumHeaders...)
	serve("UploadPartCopy", followsEncryption(uploadPartCopy), append([]string{copySource, copySourceRange}, sourceConditions...)...)
	serve("AbortMultipartUpload", abortMultipartUpload)
}

func createMultipartUpload(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	started := &upload{id: rand.Text() + rand.Text(), draft: object{Key: c.key}, parts: uploadedParts{}}
	if err := c.describe(&started.draft); err != nil {
		return err
	}
	if started.draft.Checksum, err = c.uploadChecksum(); err != nil {
		return err
	}
	if err := bucket.start(started); err != nil {
		return err
	}
	c.showNewVersion(&started.draft)
	c.showEncryption()
	if sum := started.draft.Checksum; sum.Algorithm != "" {
		c.set(checksumChoice, sum.Algorithm)
		c.set(checksumType, sum.Kind)
	}
	return c.write(struct {
		XMLName  xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ InitiateMultipartUploadResult"`
		Bucket   string
		Key      text
		UploadID string `xml:"UploadId"`
	}{Bucket: bucket.name, Key: text(c.key), UploadID: started.id})
}

// uploadChecksum returns the algorithm and the kind of the checksum that the finished object is to
// have. Only a CRC can be computed for the whole object from its parts, and CRC64NVME only so.
func (c *call) uploadChecksum() (checksum, error) {
	kind, err := c.chosenKind()
	if err != nil {
		return checksum{}, err
	}
	chosen, err := c.chosenAlgorithm()
	if err != nil {
		return checksum{}, err
	}
	if chosen == nil {
		if kind != "" {
			return checksum{}, badRequest("InvalidRequest", "The x-amz-checksum-type header can only be used with the x-amz-checksum-algorithm header.")
		}
		return checksum{}, nil
	}
	isWhole := chosen.name == defaultChecksum
	if kind == composite && isWhole || kind == fullObject && !chosen.isCRC() {
		return checksum{}, badRequest("InvalidRequest", "The "+kind+" checksum type cannot be used with the "+strings.ToLower(chosen.name)+" checksum algorithm.")
	}
	if kind == "" {
		kind = composite
		if isWhole {
			kind = fullObject
		}
	}
	return checksum{Algorithm: chosen.name, Kind: kind}, nil
}

// target finds the bucket and the open upload that a request names.
func (c *call) target() (*bucket, *upload, error) {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return nil, nil, err
	}
	id, _ := c.parameter("uploadId")
	found, err := bucket.upload(c.key, id)
	return bucket, found, err
}

// partNumber reads the number of a part from the query. It is 0 when there is none.
func (c *call) partNumber() (int, error) {
	value, given := c.parameter("partNumber")
	if !given {
		return 0, nil
	}
	number, err := strconv.Atoi(value)
	if err != nil || number < 1 || number > maxPartNumber {
		return 0, invalidArgument("Part number must be an integer between 1 and 10000, inclusive", "partNumber", value)
	}
	return number, nil
}

func uploadPart(c *call) error {
	number, err := c.partNumber()
	if err != nil {
		return err
	}
	bucket, open, err := c.target()
	if err != nil {
		return err
	}
	if err := c.requireLength(); err != nil {
		return err
	}
	expected := open.draft.Checksum.Algorithm
	if claimed, err := c.claimedChecksum(); err == nil && expected != "" && claimed.algorithm != nil && claimed.name != expected {
		return badRequest("InvalidRequest", "Checksum Type mismatch occurred, expected checksum Type: "+strings.ToLower(expected)+
			", actual checksum Type: "+strings.ToLower(claimed.name))
	}
	writer := &pieceWriter{pieces: &c.server.store.pieces}
	defer writer.discard()
	body, err := c.receive(writer, expected)
	if err != nil {
		return err
	}
	kept, err := bucket.finishPart(open, number, writer, body)
	if err != nil {
		return err
	}
	c.showNewVersion(&open.draft)
	c.showEncryption()
	c.set("ETag", quote(kept.ETag))
	c.writeChecksum(checksum{Algorithm: body.checksum.Algorithm, Value: body.checksum.Value})
	c.begin(http.StatusOK)
	return nil
}

// finishPart adds what was written as a part of the upload.
func (b *bucket) finishPart(to *upload, number int, writer *pieceWriter, body received) (*uploadedPart, error) {
	content, err := writer.finish()
	if err != nil {
		return nil, err
	}
	added := &uploadedPart{part{Number: number, Size: body.size, ETag: hex.EncodeToString(body.md5)}, time.Now(), content}
	// The checksum of a part counts only when the upload has asked for one.
	if to.draft.Checksum.Algorithm != "" {
		added.Checksum = checksum{Algorithm: body.checksum.Algorithm, Value: body.checksum.Value}
	}
	if err := b.keep(to, added); err != nil {
		content.release()
		return nil, err
	}
	return added, nil
}

func uploadPartCopy(c *call) error {
	number, err := c.partNumber()
	if err != nil {
		return err
	}
	bucket, open, err := c.target()
	if err != nil {
		return err
	}
	source, err := c.openSource()
	if err != nil {
		return err
	}
	defer source.Content.release()
	from, length, err := c.readSourceRange(source.Size)
	if err != nil {
		return err
	}
	if err := checkCopySize(length); err != nil {
		return err
	}
	writer := &pieceWriter{pieces: &c.server.store.pieces}
	defer writer.discard()
	sums := newSums(open.draft.Checksum.Algorithm)
	if err := source.Content.send(io.MultiWriter(writer, sums), from, length); err != nil {
		return err
	}
	kept, err := bucket.finishPart(open, number, writer, received{length, sums.md5.Sum(nil), sums.result()})
	if err != nil {
		return err
	}
	c.showSource(source)
	c.showNewVersion(&open.draft)
	c.showEncryption()
	return c.write(struct {
		XMLName      xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyPartResult"`
		LastModified string
		ETag         string
		checksumFields
	}{LastModified: timestamp(kept.modified), ETag: quote(kept.ETag), checksumFields: kept.Checksum.fields()})
}

// readSourceRange returns the bytes of the source that a part copies. Its form is stricter than that
// of the range of a read.
func (c *call) readSourceRange(size int64) (from, length int64, err error) {
	header := c.header(copySourceRange)
	if header == "" {
		return 0, size, nil
	}
	first, last, _ := strings.Cut(strings.TrimPrefix(header, "bytes="), "-")
	start, startError := strconv.ParseUint(first, 10, 63)
	end, endError := strconv.ParseUint(last, 10, 63)
	switch {
	case !strings.HasPrefix(header, "bytes=") || startError != nil || endError != nil || end < start:
		return 0, 0, invalidArgument("The x-amz-copy-source-range value must be of the form bytes=first-last where first and last are the zero-based offsets of the first and last bytes to copy",
			copySourceRange, header)
	case int64(start) >= size:
		return 0, 0, badRequest("InvalidRequest", "The specified copy range is invalid for the source object size")
	case int64(end) >= size:
		return 0, 0, invalidArgument("Range specified is not valid for source object of size: "+strconv.FormatInt(size, 10), copySourceRange, header)
	}
	return int64(start), int64(end-start) + 1, nil
}

func checkCopySize(size int64) error {
	if size > maxUpload {
		return badRequest("InvalidRequest", "The specified copy source is larger than the maximum allowable size for a copy source: "+strconv.Itoa(maxUpload))
	}
	return nil
}

func abortMultipartUpload(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	id, _ := c.parameter("uploadId")
	ended, err := bucket.abort(c.key, id)
	if err != nil {
		return err
	}
	c.showNewVersion(&ended.draft)
	c.begin(http.StatusNoContent)
	return nil
}
