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
	Kind      string // fullObject, or composite for a checksum over the checksums of the parts. A part has none.
	Value     string // in base64. A composite value ends in a dash and the number of parts.
}

const (
	fullObject = "FULL_OBJECT"
	composite  = "COMPOSITE"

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

const (
	checksumPrefix = "x-amz-checksum-"
	checksumChoice = "x-amz-checksum-algorithm"
	checksumType   = "x-amz-checksum-type"
)

// unserved holds the algorithms that AWS has and this server lacks.
var unserved = []string{"MD5", "SHA512", "XXHASH128", "XXHASH3", "XXHASH64"}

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

// chosenAlgorithm returns the algorithm that the client wants S3 to use, or nil.
func (c *call) chosenAlgorithm() (*algorithm, error) {
	name := c.header(checksumChoice)
	found := findAlgorithm(name)
	if slices.Contains(unserved, strings.ToUpper(name)) {
		return nil, unsupported("the checksum " + strings.ToUpper(name))
	}
	if name != "" && found == nil {
		return nil, badRequest("InvalidRequest", "Checksum algorithm provided is unsupported. Please try again with any of the valid types: "+
			"[CRC32, CRC32C, CRC64NVME, MD5, SHA1, SHA256, SHA512, XXHASH128, XXHASH3, XXHASH64]")
	}
	return found, nil
}

// chosenKind returns what the checksum of a multipart upload is to cover, or nothing.
func (c *call) chosenKind() (string, error) {
	kind := strings.ToUpper(c.header(checksumType))
	if kind != "" && kind != fullObject && kind != composite {
		return "", badRequest("InvalidRequest", "Value for "+checksumType+" header is invalid.")
	}
	return kind, nil
}

// claimedChecksum returns a claim without an algorithm when the client sends no checksum.
func (c *call) claimedChecksum() (claim, error) {
	found, err := c.findClaim()
	if err == nil && found.algorithm != nil && !found.trailing {
		err = found.checkForm()
	}
	return found, err
}

func (c *call) findClaim() (claim, error) {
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
	return found, nil
}

func severalChecksums() error {
	return badRequest("InvalidRequest", "Expecting a single x-amz-checksum- header. Multiple checksum Types are not allowed.")
}

func (c claim) checkForm() error {
	if !c.accepts(c.value) {
		return badRequest("InvalidRequest", "Value for "+checksumHeader(c.name)+" header is invalid.")
	}
	return nil
}

func (a *algorithm) isCRC() bool { return strings.HasPrefix(a.name, "CRC") }

// accepts reports whether a value has the form that the algorithm gives it.
func (a *algorithm) accepts(value string) bool {
	decoded, err := base64.StdEncoding.DecodeString(value)
	return err == nil && len(decoded) == a.new().Size()
}

// check compares the claim with the checksum of what arrived.
func (c claim) check(found checksum) error {
	if c.value != "" && c.value != found.Value {
		return badRequest("BadDigest", "The "+c.name+" you specified did not match the calculated checksum.")
	}
	return nil
}

// writeChecksum tells the client the checksum of an object, or of a part, which has no kind.
func (c *call) writeChecksum(sum checksum) {
	if sum.Algorithm != "" {
		c.set(checksumHeader(sum.Algorithm), sum.Value)
	}
	if sum.Kind != "" {
		c.set(checksumType, sum.Kind)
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
	if c.Algorithm != "" {
		*fields.of(c.Algorithm) = c.Value
	}
	return fields
}

// of returns the field of an algorithm.
func (f *checksumFields) of(algorithm string) *string {
	switch algorithm {
	case "CRC32":
		return &f.ChecksumCRC32
	case "CRC32C":
		return &f.ChecksumCRC32C
	case defaultChecksum:
		return &f.ChecksumCRC64NVME
	case "SHA1":
		return &f.ChecksumSHA1
	default:
		return &f.ChecksumSHA256
	}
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
