package s3

import (
	"encoding/xml"
	"slices"
	"strings"
)

const (
	wantedAttributes = "x-amz-object-attributes"
	attributesLimit  = "x-amz-max-parts"
	attributesMarker = "x-amz-part-number-marker"
)

func init() {
	serve("GetObjectAttributes", followsEncryption(getObjectAttributes), "versionId", wantedAttributes, attributesLimit, attributesMarker)
}

// partAttributes describes the parts of an object. Each part appears only when it has a checksum of
// its own, which it has under a composite one.
type partAttributes struct {
	PartsCount int
	*partList
}

type partList struct {
	PartNumberMarker     int
	NextPartNumberMarker int
	MaxParts             int
	IsTruncated          bool
	Part                 []attributedPart
}

type attributedPart struct {
	PartNumber int
	Size       int64
	checksumFields
}

func getObjectAttributes(c *call) error {
	wanted, err := c.readAttributes()
	if err != nil {
		return err
	}
	found, _, err := c.find()
	if err != nil {
		return err
	}
	c.set("Last-Modified", httpDate(found.Modified))
	answer := struct {
		XMLName      xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ GetObjectAttributesResponse"`
		ETag         string   `xml:",omitempty"`
		Checksum     *checksumFields
		ObjectParts  *partAttributes
		StorageClass string `xml:",omitempty"`
		ObjectSize   *int64
	}{}
	for _, name := range wanted {
		switch name {
		case "ETag":
			answer.ETag = found.ETag
		case "Checksum":
			sum := found.Checksum
			sum.Value, _, _ = strings.Cut(sum.Value, "-")
			fields := sum.fields()
			answer.Checksum = &fields
		case "ObjectParts":
			if answer.ObjectParts, err = c.partAttributes(found); err != nil {
				return err
			}
		case "StorageClass":
			answer.StorageClass = found.StorageClass
		case "ObjectSize":
			answer.ObjectSize = &found.Size
		}
	}
	return c.write(answer)
}

func (c *call) readAttributes() ([]string, error) {
	given := c.headers.Values(wantedAttributes)
	if len(given) == 0 {
		return nil, badRequest("InvalidRequest", "The x-amz-object-attributes header specifying the attributes to be retrieved is either missing or empty")
	}
	names := strings.Split(strings.TrimRight(strings.Join(given, ","), ","), ",") // S3 accepts a comma at the end.
	for i, name := range names {
		names[i] = strings.TrimSpace(name)
		if !slices.Contains([]string{"ETag", "Checksum", "ObjectParts", "StorageClass", "ObjectSize"}, names[i]) {
			return nil, invalidArgument("Invalid attribute name specified.", wantedAttributes, names[i])
		}
	}
	return names, nil
}

// partAttributes returns nil for an object that did not come in parts.
func (c *call) partAttributes(found *object) (*partAttributes, error) {
	limit, err := readNumber(attributesLimit, c.header(attributesLimit), maxPage)
	if err != nil {
		return nil, err
	}
	after, err := readNumber(attributesMarker, c.header(attributesMarker), 0)
	if err != nil || found.Parts == nil {
		return nil, err
	}
	described := &partAttributes{PartsCount: len(found.Parts)}
	if found.Checksum.Kind != composite {
		return described, nil
	}
	if limit < 0 {
		described.partList = &partList{after, limit, limit, true, nil} // as AWS answers it
		return described, nil
	}
	limit = min(limit, maxPage)
	page := pageOfParts(found.Parts, after, limit)
	described.partList = &partList{after, lastNumber(page.items), limit, page.truncated, make([]attributedPart, len(page.items))}
	for i, one := range page.items {
		described.Part[i] = attributedPart{one.Number, one.Size, one.Checksum.fields()}
	}
	return described, nil
}
