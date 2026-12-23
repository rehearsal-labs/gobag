package s3

import (
	"encoding/base64"
	"encoding/xml"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultRegion = "us-east-1"
	objectLock    = "x-amz-bucket-object-lock-enabled"
	maxBuckets    = 10000
	minBucketName = 3
	tokenPrefix   = "gobag:"
)

var (
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	bucketIP   = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`)
	regionName = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d+$`)
)

func init() {
	serve("CreateBucket", createBucket, objectLock)
	serve("HeadBucket", headBucket)
	serve("DeleteBucket", deleteBucket)
	serve("ListBuckets", listBuckets, "bucket-region", "continuation-token", "max-buckets", "prefix")
	serve("GetBucketLocation", getBucketLocation)
}

// isBucketName knows the rules for names, and the beginnings and endings that AWS keeps for itself.
func isBucketName(name string) bool {
	if !bucketName.MatchString(name) || strings.Contains(name, "..") || bucketIP.MatchString(name) {
		return false
	}
	for _, reserved := range []string{"xn--", "sthree-", "amzn-s3-demo-"} {
		if strings.HasPrefix(name, reserved) {
			return false
		}
	}
	for _, reserved := range []string{"-s3alias", "--ol-s3", ".mrap", "--x-s3", "--table-s3"} {
		if strings.HasSuffix(name, reserved) {
			return false
		}
	}
	return true
}

func invalidBucketName(name string) error {
	return badRequest("InvalidBucketName", "The specified bucket is not valid.", "BucketName", name)
}

func arn(bucket string) string { return "arn:aws:s3:::" + bucket }

func createBucket(c *call) error {
	if !isBucketName(c.bucket) {
		return invalidBucketName(c.bucket)
	}
	grants, err := c.headerACL()
	if err != nil {
		return err
	}
	constraint, tags, err := c.readNewBucket()
	if err != nil {
		return err
	}
	region, err := c.newRegion(constraint)
	if err != nil {
		return err
	}
	added := &bucket{name: c.bucket, region: region, constraint: constraint, created: time.Now(), acl: grants, tags: tags}
	if strings.EqualFold(c.header(objectLock), "true") {
		added.versioning.Status, added.locks = versioningEnabled, &lockConfiguration{ObjectLockEnabled: "Enabled"}
	}
	if existing := c.server.store.create(added); existing != nil {
		// Only the oldest region lets the owner create a bucket again, and sets its ACL anew.
		if existing.region != defaultRegion || region != defaultRegion || len(tags) > 0 {
			return fail(http.StatusConflict, "BucketAlreadyOwnedByYou",
				"Your previous request to create the named bucket succeeded and you already own it.", "BucketName", c.bucket)
		}
		existing.setACL(grants)
	}
	location := "/" + c.bucket
	if region != defaultRegion {
		location = "http://" + c.bucket + "." + c.request.Host + "/"
	}
	c.set("Location", location)
	c.set("x-amz-bucket-arn", arn(c.bucket))
	c.begin(http.StatusOK)
	return nil
}

// readNewBucket reads the document that may come with a new bucket.
func (c *call) readNewBucket() (constraint string, tags []tag, err error) {
	var sent struct {
		XMLName            xml.Name
		LocationConstraint *string
		Location           *struct{ Name, Type *string }
		Bucket             *struct{ DataRedundancy, Type *string }
		Tags               *struct{ Tag []tag }
	}
	if _, err := c.exactDocument(&sent); err != nil {
		return "", nil, err
	}
	if sent.Location != nil || sent.Bucket != nil {
		return "", nil, unsupported("a directory bucket in CreateBucket")
	}
	if sent.LocationConstraint != nil {
		constraint = *sent.LocationConstraint
	}
	if sent.Tags == nil || len(sent.Tags.Tag) == 0 {
		return constraint, nil, nil
	}
	if signed := c.signature.region; constraint != "" && constraint != signed && regionName.MatchString(signed) {
		return "", nil, badRequest("InvalidLocationConstraint", "The specified location-constraint is not valid with tagging in this region.",
			"LocationConstraint", constraint)
	}
	return constraint, sent.Tags.Tag, checkNewTags(sent.Tags.Tag)
}

// newRegion decides where a bucket is created. The region of the signature stands for the endpoint
// that the request would have gone to.
func (c *call) newRegion(constraint string) (string, error) {
	signed := c.signature.region
	wanted := constraint
	if constraint == "EU" {
		wanted = "eu-west-1"
	}
	switch {
	case signed == defaultRegion:
		if constraint == "" {
			return defaultRegion, nil
		}
		if wanted == defaultRegion || !regionName.MatchString(wanted) {
			return "", badRequest("InvalidLocationConstraint", "The specified location-constraint is not valid", "LocationConstraint", constraint)
		}
		return wanted, nil
	case !regionName.MatchString(signed):
		// Names such as "auto" or "local" belong to other S3 servers, and have no rule on AWS.
		if constraint != "" {
			return wanted, nil
		}
		return signed, nil
	case constraint == "":
		return "", incompatibleRegion("unspecified")
	case wanted != signed:
		return "", incompatibleRegion(constraint)
	}
	return wanted, nil
}

func incompatibleRegion(constraint string) error {
	return badRequest("IllegalLocationConstraintException",
		"The "+constraint+" location constraint is incompatible for the region specific endpoint this request was sent to.")
}

func headBucket(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	c.set("x-amz-bucket-region", bucket.region)
	c.set("x-amz-bucket-arn", arn(bucket.name))
	c.set("x-amz-access-point-alias", "false")
	c.set("Content-Type", "application/xml")
	c.begin(http.StatusOK)
	return nil
}

func deleteBucket(c *call) error {
	if err := c.server.store.delete(c.bucket); err != nil {
		return err
	}
	c.begin(http.StatusNoContent)
	return nil
}

func getBucketLocation(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	location := bucket.constraint
	if location == "" && bucket.region != defaultRegion {
		location = bucket.region
	}
	return c.write(struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LocationConstraint"`
		Value   string   `xml:",chardata"`
	}{Value: location})
}

func listBuckets(c *call) error {
	type entry struct {
		Name         string
		CreationDate string
		BucketRegion string `xml:",omitempty"`
		BucketArn    string
	}
	prefix, _ := c.parameter("prefix")
	region, filtered := c.parameter("bucket-region")
	if filtered && !regionName.MatchString(region) {
		return invalidArgument("Argument value "+region+" is not a valid AWS Region", "bucket-region", region)
	}
	// The region is shown only to a request that uses one of the parameters.
	asked := slices.ContainsFunc(c.query, func(one parameter) bool { return !strings.HasPrefix(strings.ToLower(one.name), "x-") })
	query := listing{prefix: prefix, limit: maxBuckets}
	if value, found := c.parameter("max-buckets"); found {
		limit, err := strconv.Atoi(value)
		if err != nil || limit < 1 || limit > maxBuckets {
			return invalidArgument("Argument max-buckets must be an integer between 1 and 10000", "max-buckets", value)
		}
		query.limit = limit
	}
	if token, found := c.parameter("continuation-token"); found {
		var err error
		if query.after, err = readToken(token); err != nil {
			return err
		}
	}

	all := c.server.store.list()
	names, byName := make([]string, len(all)), map[string]*bucket{}
	for i, one := range all {
		names[i], byName[one.name] = one.name, one
	}
	found := list(names, query, func(name string) []entry {
		one := byName[name]
		if filtered && one.region != region {
			return nil
		}
		result := entry{Name: name, CreationDate: timestamp(one.created), BucketArn: arn(name)}
		if asked {
			result.BucketRegion = one.region
		}
		return []entry{result}
	})
	answer := struct {
		XMLName           xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListAllMyBucketsResult"`
		Owner             string   `xml:"Owner>ID"`
		Buckets           []entry  `xml:"Buckets>Bucket"`
		Prefix            text     `xml:",omitempty"`
		ContinuationToken string   `xml:",omitempty"`
	}{Owner: owner, Buckets: found.items, Prefix: text(prefix)}
	if found.truncated {
		answer.ContinuationToken = newToken(found.last)
	}
	return c.write(answer)
}

// newToken hides the name behind which the next page starts.
func newToken(last string) string {
	return base64.StdEncoding.EncodeToString([]byte(tokenPrefix + last))
}

func readToken(token string) (string, error) {
	decoded, _ := base64.StdEncoding.DecodeString(token)
	last, found := strings.CutPrefix(string(decoded), tokenPrefix)
	if !found {
		return "", badRequest("InvalidArgument", "The continuation token provided is incorrect", "ArgumentName", "continuation-token")
	}
	return last, nil
}
