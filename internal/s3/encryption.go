package s3

import (
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"slices"
)

const (
	encryptionMethod    = "x-amz-server-side-encryption"
	encryptionKey       = encryptionMethod + "-aws-kms-key-id"
	encryptionContext   = encryptionMethod + "-context"
	encryptionBucketKey = encryptionMethod + "-bucket-key-enabled"

	managedKeys = "AES256" // the method with keys that S3 manages
	noBlocked   = "NONE"
)

var (
	kmsMethods = []string{"aws:kms", "aws:kms:dsse"}

	// customerKeys holds the headers of an encryption with a key that each request brings along.
	customerKeys = []string{encryptionMethod + "-customer-algorithm", encryptionMethod + "-customer-key", encryptionMethod + "-customer-key-md5"}
)

// encryptionRule is how a bucket encrypts an object whose request does not say it.
type encryptionRule struct {
	Method    string `xml:"ApplyServerSideEncryptionByDefault>SSEAlgorithm"`
	BucketKey bool   `xml:"BucketKeyEnabled"`
	Blocked   string `xml:"BlockedEncryptionTypes>EncryptionType"`
}

func init() {
	for _, name := range []string{"PutObject", "CopyObject", "CreateMultipartUpload"} {
		accept(name, append(customerKeys, encryptionMethod, encryptionKey, encryptionContext, encryptionBucketKey)...)
	}
	onRead(func(c *call, _ *object) { c.showEncryption() })
	serve("GetBucketEncryption", getBucketEncryption)
	serve("PutBucketEncryption", putBucketEncryption)
	serve("DeleteBucketEncryption", deleteBucketEncryption)
}

// showEncryption answers that S3 encrypted the object with its own keys, as S3 does with each object.
// This server encrypts nothing: it keeps the data as it came, and only answers as S3 does.
func (c *call) showEncryption() { c.set(encryptionMethod, managedKeys) }

// checkEncryption lets a write ask for what each object gets anyway. It refuses the other kinds, so
// that no object is kept as if it had been encrypted like that.
func (c *call) checkEncryption() error {
	method, context, bucketKey := c.header(encryptionMethod), c.header(encryptionContext), c.header(encryptionBucketKey)
	isKMS, hasKey := slices.Contains(kmsMethods, method), c.header(encryptionKey) != ""
	byCustomer := slices.ContainsFunc(customerKeys, func(name string) bool { return c.header(name) != "" })
	switch {
	case bucketKey != "" && bucketKey != "true" && bucketKey != "false":
		return badRequest("InvalidArgument", "Value should be either 'true' or 'false'", "ArgumentName", encryptionBucketKey)
	case context != "" && !isEncryptionContext(context):
		return invalidArgument("The header '"+encryptionContext+"' shall be Base64-encoded UTF-8 string holding JSON which represents a string-string map",
			encryptionContext, context)
	case !isKMS && (context != "" || hasKey && !byCustomer):
		details := []string{"ArgumentName", encryptionMethod}
		if method != "" {
			details = append(details, "ArgumentValue", method)
		}
		return badRequest("InvalidArgument", "Server Side Encryption with AWS KMS managed key requires HTTP header x-amz-server-side-encryption : aws:kms", details...)
	case byCustomer && method != "":
		return invalidArgument("Server Side Encryption with Customer provided key is incompatible with the encryption method specified", encryptionMethod, method)
	case byCustomer && hasKey:
		return invalidArgument("Multiple server side encryption methods are specified, only one method is allowed", encryptionMethod, "")
	case byCustomer:
		return unsupported("encryption with a customer's key (the headers " + encryptionMethod + "-customer-...)")
	case isKMS:
		return unsupported("encryption with KMS keys (the header " + encryptionMethod + ": " + method + ")")
	case method != "" && method != managedKeys:
		return invalidArgument("The encryption method specified is not supported", encryptionMethod, method)
	}
	return nil
}

func isEncryptionContext(header string) bool {
	decoded, err := base64.StdEncoding.DecodeString(header)
	var pairs map[string]string
	return err == nil && json.Unmarshal(decoded, &pairs) == nil && pairs != nil
}

// followsEncryption wraps an operation on an object or upload whose encryption is settled already, and
// which S3 lets nobody name again.
func followsEncryption(act action) action {
	return func(c *call) error {
		if method := c.header(encryptionMethod); method != "" {
			return invalidArgument(encryptionMethod+" header is not supported for this operation.", encryptionMethod, method)
		}
		return act(c)
	}
}

func getBucketEncryption(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	rule := readSetting(bucket, &bucket.encryption)
	if rule == nil {
		rule = &encryptionRule{Method: managedKeys, Blocked: "SSE-C"}
	}
	return c.write(struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ServerSideEncryptionConfiguration"`
		Rule    *encryptionRule
	}{Rule: rule})
}

func putBucketEncryption(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	rule, err := c.readEncryptionRule()
	if err != nil {
		return err
	}
	writeSetting(bucket, &bucket.encryption, rule)
	c.begin(http.StatusOK)
	return nil
}

func (c *call) readEncryptionRule() (*encryptionRule, error) {
	var sent struct {
		XMLName xml.Name `xml:"ServerSideEncryptionConfiguration"`
		Rule    []struct {
			ApplyServerSideEncryptionByDefault *struct {
				SSEAlgorithm   string
				KMSMasterKeyID *string
			}
			BucketKeyEnabled       *bool
			BlockedEncryptionTypes *struct{ EncryptionType []string }
		}
	}
	if err := needed(c.exactDocument(&sent)); err != nil {
		return nil, err
	}
	if len(sent.Rule) != 1 {
		return nil, malformedXML()
	}
	wanted, rule := sent.Rule[0], &encryptionRule{Method: managedKeys, Blocked: "SSE-C"}
	if wanted.BucketKeyEnabled != nil {
		rule.BucketKey = *wanted.BucketKeyEnabled
	}
	if blocked := wanted.BlockedEncryptionTypes; blocked != nil {
		types := blocked.EncryptionType
		switch {
		case len(types) == 0:
			return nil, badRequest("InvalidArgument", "if BlockedEncryptionTypes is specified, it must contain at least one encryption type",
				"ArgumentName", "BlockedEncryptionTypes must contain at least one encryption type when specified")
		case slices.ContainsFunc(types, func(one string) bool { return one != noBlocked && one != "SSE-C" }):
			return nil, malformedXML()
		case len(types) > 1 && slices.Contains(types, noBlocked):
			return nil, badRequest("InvalidArgument", "if NONE is specified as a blocked encryption type, it must be the only entry in the list",
				"ArgumentName", "BlockedEncryptionTypes cant have any other field if NONE is present")
		}
		rule.Blocked = types[0]
	}
	if standard := wanted.ApplyServerSideEncryptionByDefault; standard != nil {
		switch {
		case slices.Contains(kmsMethods, standard.SSEAlgorithm):
			return nil, unsupported("encryption with KMS keys (" + standard.SSEAlgorithm + " in PutBucketEncryption)")
		case standard.SSEAlgorithm != managedKeys:
			return nil, malformedXML()
		case standard.KMSMasterKeyID != nil:
			return nil, badRequest("InvalidArgument", "a KMSMasterKeyID is not applicable if the default sse algorithm is not aws:kms or aws:kms:dsse",
				"ArgumentName", "ApplyServerSideEncryptionByDefault")
		}
	}
	return rule, nil
}

func deleteBucketEncryption(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	writeSetting(bucket, &bucket.encryption, nil)
	c.begin(http.StatusNoContent)
	return nil
}
