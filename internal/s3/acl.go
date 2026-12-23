package s3

import (
	"encoding/xml"
	"net/http"
	"slices"
	"strings"
)

// owner is the ID of the only account.
var owner = digest([]byte("gobag"))

const (
	fullControl    = "FULL_CONTROL"
	allUsers       = "http://acs.amazonaws.com/groups/global/AllUsers"
	everyAccount   = "http://acs.amazonaws.com/groups/global/AuthenticatedUsers"
	logDelivery    = "http://acs.amazonaws.com/groups/s3/LogDelivery"
	imageService   = "6aa5a366c34c1cbe25dc49211496e913e0351eb0e8c37aa3477e40942ec6b97c" // reads machine images for EC2
	schemaInstance = "http://www.w3.org/2001/XMLSchema-instance"
)

// grant gives a permission to an account or to a group. All grants are kept and shown. Only those to
// everyone open something, because there are no other accounts.
type grant struct{ ID, URI, Permission string }

var (
	private = []grant{{ID: owner, Permission: fullControl}}

	cannedACLs = map[string][]grant{
		"private":                   private,
		"public-read":               {private[0], {URI: allUsers, Permission: "READ"}},
		"public-read-write":         {private[0], {URI: allUsers, Permission: "READ"}, {URI: allUsers, Permission: "WRITE"}},
		"authenticated-read":        {private[0], {URI: everyAccount, Permission: "READ"}},
		"aws-exec-read":             {private[0], {ID: imageService, Permission: "READ"}},
		"bucket-owner-read":         private,
		"bucket-owner-full-control": private,
		"log-delivery-write":        {private[0], {URI: logDelivery, Permission: "WRITE"}, {URI: logDelivery, Permission: "READ_ACP"}},
	}

	grantHeaders = []struct{ header, permission string }{
		{"x-amz-grant-full-control", fullControl}, {"x-amz-grant-read", "READ"}, {"x-amz-grant-write", "WRITE"},
		{"x-amz-grant-read-acp", "READ_ACP"}, {"x-amz-grant-write-acp", "WRITE_ACP"},
	}
)

// everyone names the permission that opens an operation to a request without a signature, on the object
// for a read of it and on the bucket for the rest. Any other operation needs a signature.
var everyone = map[string]string{
	"GetObject": "READ", "HeadObject": "READ",
	"HeadBucket": "READ", "ListObjects": "READ", "ListObjectsV2": "READ", "ListObjectVersions": "READ", "ListMultipartUploads": "READ",
	"PutObject": "WRITE", "PostObject": "WRITE", "DeleteObject": "WRITE", "DeleteObjects": "WRITE",
}

func init() {
	headers := []string{"x-amz-acl"}
	for _, one := range grantHeaders {
		headers = append(headers, one.header)
	}
	for _, name := range []string{"CreateBucket", "PutObject", "CopyObject", "CreateMultipartUpload"} {
		accept(name, headers...)
	}
	serve("GetBucketAcl", getBucketACL)
	serve("PutBucketAcl", putBucketACL, headers...)
	serve("GetObjectAcl", getObjectACL, "versionId")
	serve("PutObjectAcl", putObjectACL, append(headers, "versionId")...)
	onWrite(func(c *call, written *object) (err error) {
		written.ACL, err = c.headerACL()
		return err
	})
}

// authorize checks access. A new AWS bucket is private to its owner, and whoever signs is the owner.
func (c *call) authorize() error {
	// The signature of a form is in the body, which the operation reads.
	if c.signature.accessKey != "" || c.operation.name == "PostObject" {
		return nil
	}
	return c.checkGrants()
}

// checkGrants lets a request without a signature pass if a grant to everyone covers it.
func (c *call) checkGrants() error {
	needed := everyone[c.operation.name]
	version, hasVersion := c.parameter("versionId")
	// Only the owner can delete a version for good.
	if needed == "" || needed == "WRITE" && hasVersion {
		return accessDenied()
	}
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	grants := bucket.grants()
	if needed == "READ" && c.operation.level == objectLevel {
		// Only somebody who may list the bucket learns that an object is missing.
		if found, err := bucket.find(c.key, version); err == nil {
			grants = found.ACL
		}
	}
	if !slices.ContainsFunc(grants, func(one grant) bool {
		return one.URI == allUsers && (one.Permission == needed || one.Permission == fullControl)
	}) {
		return accessDenied()
	}
	return nil
}

func accessDenied() error { return fail(http.StatusForbidden, "AccessDenied", "Access Denied") }

// headerACL reads the ACL from the headers. It is nil when there are none.
func (c *call) headerACL() ([]grant, error) {
	var grants []grant
	for _, one := range grantHeaders {
		value := c.header(one.header)
		if value == "" {
			continue
		}
		for part := range strings.SplitSeq(value, ",") {
			kind, name, _ := strings.Cut(strings.TrimSpace(part), "=")
			name = strings.Trim(name, `"`)
			given := grant{Permission: one.permission}
			switch kind {
			case "uri":
				given.URI = name
			case "id":
				given.ID = name
			default:
				return nil, invalidArgument("Argument format not recognized", one.header, value)
			}
			if err := given.check("uri", "id"); err != nil {
				return nil, err
			}
			grants = append(grants, given)
		}
	}
	name := c.header("x-amz-acl")
	if name == "" {
		return grants, nil
	}
	if grants != nil {
		return nil, badRequest("InvalidRequest", "Specifying both Canned ACLs and Header Grants is not allowed")
	}
	canned := cannedACLs[name]
	if canned == nil {
		return nil, invalidArgument("", "x-amz-acl", name)
	}
	return canned, nil
}

// check names the wrong part of a grant as the headers or as the document call it.
func (g grant) check(uri, id string) error {
	switch {
	case g.URI != "" && !slices.Contains([]string{allUsers, everyAccount, logDelivery}, g.URI):
		return invalidArgument("Invalid group uri", uri, g.URI)
	case g.URI == "" && !isHash(g.ID):
		return invalidArgument("Invalid id", id, g.ID)
	}
	return nil
}

type accessPolicy struct {
	Owner  struct{ ID string }
	Grants *struct {
		Grant []struct {
			Grantee struct {
				Type string `xml:"type,attr"`
				ID   string
				URI  string
			}
			Permission string
		}
	} `xml:"AccessControlList"`
}

// newACL reads the ACL of a request that sets one, from the headers or from the body.
func (c *call) newACL() ([]grant, error) {
	grants, err := c.headerACL()
	if err != nil {
		return nil, err
	}
	var policy accessPolicy
	found, err := c.document(&policy)
	switch {
	case err != nil:
		return nil, malformedACL(err)
	case found && grants != nil:
		return nil, badRequest("UnexpectedContent", "This request does not support content")
	case grants != nil:
		return grants, nil
	case !found:
		return nil, badRequest("MissingSecurityHeader", "Your request was missing a required header", "MissingHeaderName", "x-amz-acl")
	case policy.Owner.ID == "" || policy.Grants == nil:
		return nil, malformedACL(malformedXML())
	case !isHash(policy.Owner.ID):
		return nil, invalidArgument("Invalid id", "CanonicalUser/ID", policy.Owner.ID)
	}
	grants = []grant{}
	for _, one := range policy.Grants.Grant {
		given := grant{one.Grantee.ID, one.Grantee.URI, one.Permission}
		known := one.Permission == fullControl || one.Permission == "READ" || one.Permission == "WRITE" || one.Permission == "READ_ACP" || one.Permission == "WRITE_ACP"
		if !known || one.Grantee.Type != "CanonicalUser" && one.Grantee.Type != "Group" {
			return nil, malformedACL(malformedXML())
		}
		if err := given.check("Group/URI", "CanonicalUser/ID"); err != nil {
			return nil, err
		}
		grants = append(grants, given)
	}
	return grants, nil
}

func malformedACL(err error) error {
	if known, ok := err.(*failure); ok && known.code == "MalformedXML" {
		return badRequest("MalformedACLError", known.message)
	}
	return err
}

func (c *call) writeACL(grants []grant) error {
	type grantee struct {
		Schema string `xml:"xmlns:xsi,attr"`
		Type   string `xml:"xsi:type,attr"`
		ID     string `xml:",omitempty"`
		URI    string `xml:",omitempty"`
	}
	type granted struct {
		Grantee    grantee
		Permission string
	}
	answer := struct {
		XMLName xml.Name  `xml:"http://s3.amazonaws.com/doc/2006-03-01/ AccessControlPolicy"`
		Owner   string    `xml:"Owner>ID"`
		Grants  []granted `xml:"AccessControlList>Grant"`
	}{Owner: owner}
	if grants == nil {
		grants = private
	}
	for _, one := range grants {
		kind := "CanonicalUser"
		if one.URI != "" {
			kind = "Group"
		}
		answer.Grants = append(answer.Grants, granted{grantee{schemaInstance, kind, one.ID, one.URI}, one.Permission})
	}
	return c.write(answer)
}

func getBucketACL(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	return c.writeACL(bucket.grants())
}

func putBucketACL(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	grants, err := c.newACL()
	if err != nil {
		return err
	}
	bucket.setACL(grants)
	c.begin(http.StatusOK)
	return nil
}

func (b *bucket) grants() []grant {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	return b.acl
}

func (b *bucket) setACL(grants []grant) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	b.acl = grants
}

func getObjectACL(c *call) error {
	found, _, err := c.find()
	if err != nil {
		return err
	}
	return c.writeACL(found.ACL)
}

func putObjectACL(c *call) error {
	if _, _, err := c.find(); err != nil {
		return err
	}
	grants, err := c.newACL()
	if err != nil {
		return err
	}
	if err := c.change(always, func(changed *object) { changed.ACL = grants }); err != nil {
		return err
	}
	c.begin(http.StatusOK)
	return nil
}
