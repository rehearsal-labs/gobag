package s3

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"slices"
	"strings"
)

// checksum is the value S3 keeps with an object besides the ETag.
type checksum struct {
	Algorithm string
	Kind      string // fullObject, or composite for a checksum over the checksums of the parts
	Value     string // in base64. A composite value ends in a dash and the number of parts.
}

const (
	fullObject = "FULL_OBJECT"

	// defaultChecksum is what AWS computes when the client sends none.
	defaultChecksum = "CRC64NVME"
)

type algorithm struct {
	name string
	new  func() hash.Hash
}

var (
	castagnoli = crc32.MakeTable(crc32.Castagnoli)
	nvme       = crc64.MakeTable(0x9a6c9329ac4bc9b5)
	algorithms = []algorithm{
		{"CRC32", func() hash.Hash { return crc32.NewIEEE() }},
		{"CRC32C", func() hash.Hash { return crc32.New(castagnoli) }},
		{defaultChecksum, func() hash.Hash { return crc64.New(nvme) }},
		{"SHA1", sha1.New},
		{"SHA256", sha256.New},
	}
)

const checksumPrefix = "x-amz-checksum-"

func checksumHeader(algorithm string) string { return checksumPrefix + strings.ToLower(algorithm) }

// checksumHeaders holds the header of each algorithm, for the operations that take a checksum.
var checksumHeaders = func() []string {
	var names []string
	for _, one := range algorithms {
		names = append(names, checksumHeader(one.name))
	}
	return names
}()

// findAlgorithm is case-insensitive, and returns nil for an algorithm that S3 or this server lacks.
func findAlgorithm(name string) *algorithm {
	at := slices.IndexFunc(algorithms, func(one algorithm) bool { return strings.EqualFold(one.name, name) })
	if at < 0 {
		return nil
	}
	return &algorithms[at]
}

// claim is the checksum that a client sends with a body.
type claim struct {
	*algorithm
	value    string
	trailing bool // The value follows the body.
}

// claimedChecksum returns a claim without an algorithm when the client sends no checksum.
func (c *call) claimedChecksum() (claim, error) {
	var found claim
	for i := range algorithms {
		value := c.header(checksumHeader(algorithms[i].name))
		if value == "" {
			continue
		}
		if found.algorithm != nil {
			return found, severalChecksums()
		}
		found = claim{&algorithms[i], value, false}
	}
	for name := range strings.SplitSeq(c.header("x-amz-trailer"), ",") {
		name, isChecksum := strings.CutPrefix(strings.ToLower(strings.TrimSpace(name)), checksumPrefix)
		if !isChecksum {
			continue
		}
		if found.algorithm != nil {
			return found, severalChecksums()
		}
		if found = (claim{findAlgorithm(name), "", true}); found.algorithm == nil {
			return found, unsupported("the checksum " + strings.ToUpper(name))
		}
	}
	if found.algorithm != nil && !found.trailing {
		return found, found.checkForm()
	}
	return found, nil
}

func severalChecksums() error {
	return badRequest("InvalidRequest", "Expecting a single x-amz-checksum- header. Multiple checksum Types are not allowed.")
}

func (c claim) checkForm() error {
	if decoded, err := base64.StdEncoding.DecodeString(c.value); err != nil || len(decoded) != c.new().Size() {
		return badRequest("InvalidRequest", "Value for "+checksumHeader(c.name)+" header is invalid.")
	}
	return nil
}

// writeChecksum tells the client the checksum of an object.
func (c *call) writeChecksum(sum checksum) {
	if sum.Algorithm != "" {
		c.set(checksumHeader(sum.Algorithm), sum.Value)
		c.set("x-amz-checksum-type", sum.Kind)
	}
}

// checksumFields is how the documents of S3 spell a checksum.
type checksumFields struct {
	ChecksumCRC32     string `xml:",omitempty"`
	ChecksumCRC32C    string `xml:",omitempty"`
	ChecksumCRC64NVME string `xml:",omitempty"`
	ChecksumSHA1      string `xml:",omitempty"`
	ChecksumSHA256    string `xml:",omitempty"`
	ChecksumType      string `xml:",omitempty"`
}

func (c checksum) fields() checksumFields {
	fields := checksumFields{ChecksumType: c.Kind}
	switch c.Algorithm {
	case "CRC32":
		fields.ChecksumCRC32 = c.Value
	case "CRC32C":
		fields.ChecksumCRC32C = c.Value
	case defaultChecksum:
		fields.ChecksumCRC64NVME = c.Value
	case "SHA1":
		fields.ChecksumSHA1 = c.Value
	case "SHA256":
		fields.ChecksumSHA256 = c.Value
	}
	return fields
}

// sums computes the MD5 hash of what is written to it, which every object needs, and a checksum.
type sums struct {
	md5      hash.Hash
	checksum hash.Hash // is nil when none is wanted
	name     string
}

func newSums(name string) *sums {
	result := &sums{md5: md5.New(), name: name}
	if found := findAlgorithm(name); found != nil {
		result.checksum = found.new()
	}
	return result
}

func (s *sums) Write(b []byte) (int, error) {
	if s.checksum != nil {
		s.checksum.Write(b)
	}
	return s.md5.Write(b)
}

func (s *sums) result() checksum {
	if s.checksum == nil {
		return checksum{}
	}
	return checksum{s.name, fullObject, base64.StdEncoding.EncodeToString(s.checksum.Sum(nil))}
}
