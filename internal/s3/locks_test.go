package s3

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const day = 24 * time.Hour

// newLockBucket returns a client of a server whose bucket has object lock, and whose clock stands
// still until the test moves it.
func newLockBucket(t *testing.T) (c *client, clock *time.Time) {
	c = newClient(t)
	now := time.Date(2026, 12, 23, 10, 0, 0, 250e6, time.UTC)
	c.server.now = func() time.Time { return now }
	c.do("PUT", "/bucket", "", objectLock, "true").expect(200, "")
	return c, &now
}

// rule is the document that gives new versions a retention.
func rule(retention string) string {
	return "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention>" + retention + "</DefaultRetention></Rule></ObjectLockConfiguration>"
}

func retain(mode string, until time.Time) string {
	return "<Retention><Mode>" + mode + "</Mode><RetainUntilDate>" + timestamp(until) + "</RetainUntilDate></Retention>"
}

func legalHold(status string) string {
	return "<LegalHold><Status>" + status + "</Status></LegalHold>"
}

// expectError also checks the message, which S3 does not spell alike everywhere, and the argument.
func (a *answer) expectError(status int, code, message, argument string) *answer {
	a.t.Helper()
	if a.expect(status, code); a.element("Message") != message || a.element("ArgumentName") != argument {
		a.t.Errorf("%s answered %s", a.request, a.body)
	}
	return a
}

func (a *answer) expectProtected() *answer {
	a.t.Helper()
	return a.expectError(403, "AccessDenied", "Access Denied because object protected by object lock.", "")
}

func TestLockConfiguration(t *testing.T) {
	c := newBucket(t)
	const enabled = "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>"
	set := func(document string) *answer { return c.do("PUT", "/bucket?object-lock", document) }
	versioning := func(status string) *answer {
		return c.do("PUT", "/bucket?versioning", "<VersioningConfiguration><Status>"+status+"</Status></VersioningConfiguration>")
	}
	c.do("GET", "/bucket?object-lock", "").expect(404, "ObjectLockConfigurationNotFoundError")
	set(enabled).expect(409, "InvalidBucketState")
	versioning("Suspended").expect(200, "")
	set(enabled).expect(409, "InvalidBucketState")
	versioning("Enabled").expect(200, "")
	set(enabled).expect(200, "")
	versioning("Suspended").expect(409, "InvalidBucketState")
	versioning("Enabled").expect(200, "")

	// A new bucket with object lock keeps versions. Any other value of the header asks for nothing.
	c.do("PUT", "/locked", "", objectLock, "True").expect(200, "")
	if state := c.do("GET", "/locked?versioning", "").expect(200, "").element("Status"); state != "Enabled" {
		t.Errorf("a bucket with object lock has the versioning %q", state)
	}
	if found := c.do("GET", "/locked?object-lock", "").expect(200, ""); found.element("ObjectLockEnabled") != "Enabled" || strings.Contains(found.body, "Rule") {
		t.Errorf("unexpected configuration %s", found.body)
	}
	c.do("PUT", "/unlocked", "", objectLock, "false").expect(200, "")
	c.do("GET", "/unlocked?object-lock", "").expect(404, "ObjectLockConfigurationNotFoundError")

	set(rule("<Mode>COMPLIANCE</Mode><Years>100</Years>")).expect(200, "")
	set(rule("<Mode>GOVERNANCE</Mode><Days>36500</Days>")).expect(200, "")
	const notPositive = "Default retention period must be a positive integer value."
	set(rule("<Mode>GOVERNANCE</Mode><Days>0</Days>")).expectError(400, "InvalidArgument", notPositive, "Days")
	set(rule("<Mode>GOVERNANCE</Mode><Years/>")).expectError(400, "InvalidArgument", notPositive, "Years")
	set(rule("<Mode>GOVERNANCE</Mode><Days>36501</Days>")).expect(400, "InvalidArgument")
	set(rule("<Mode>GOVERNANCE</Mode><Years>101</Years>")).expect(400, "InvalidArgument")
	set(rule("<Mode>GOVERNANCE</Mode>")).expect(400, "InvalidRequest")
	for _, malformed := range []string{
		rule(""), rule("<Mode>governance</Mode><Days>1</Days>"), rule("<Days>1</Days>"), rule("<Mode>GOVERNANCE</Mode><Days>one</Days>"),
		rule("<Mode>GOVERNANCE</Mode><Days>1</Days><Years>1</Years>"), rule("<Mode>GOVERNANCE</Mode><Days>1</Days><Hours>1</Hours>"),
		"<ObjectLockConfiguration/>", "", strings.Replace(enabled, ">Enabled<", ">enabled<", 1), strings.Replace(rule(""), "<DefaultRetention></DefaultRetention>", "", 1),
	} {
		set(malformed).expect(400, "MalformedXML")
	}
	if refused := set(rule("<Mode>GOVERNANCE</Mode><DefaultEventHold><Days>1</Days></DefaultEventHold>")).expect(501, "NotImplemented"); !strings.Contains(refused.body, "DefaultEventHold") {
		t.Errorf("the refusal does not name what is missing: %s", refused.body)
	}
	if found := c.do("GET", "/bucket?object-lock", "").expect(200, ""); found.element("Days") != "36500" || found.element("Mode") != governance || found.element("Years") != "" {
		t.Errorf("a refused configuration changed the one of the bucket: %s", found.body)
	}
	set(enabled).expect(200, "")
	if found := c.do("GET", "/bucket?object-lock", "").expect(200, ""); strings.Contains(found.body, "Rule") {
		t.Errorf("the rule is still in %s", found.body)
	}
}

// Whatever deletes a version for good asks its lock first, until the clock has passed the retention.
func TestLocksProtectVersions(t *testing.T) {
	c, clock := newLockBucket(t)
	large := strings.Repeat("0123456789", 200_000)
	governed := c.put("/bucket/governed", large)
	compliant, held, free := c.put("/bucket/compliant", "compliant"), c.put("/bucket/held", "held"), c.put("/bucket/free", "free")
	until := clock.Add(day)
	lockAll := func(key, version string) {
		mode := map[string]string{"governed": governance, "compliant": compliance}[key]
		c.do("PUT", "/bucket/"+key+"?retention&versionId="+version, retain(mode, until)).expect(200, "").expectHeaders(versionID, version)
	}
	lockAll("governed", governed)
	lockAll("compliant", compliant)
	c.do("PUT", "/bucket/held?legal-hold", legalHold(holdOn)).expect(200, "").expectHeaders(versionID, held)

	bypass := []string{bypassGovernance, "true"}
	for key, version := range map[string]string{"governed": governed, "compliant": compliant, "held": held} {
		c.do("DELETE", "/bucket/"+key+"?versionId="+version, "").expectProtected()
	}
	c.do("DELETE", "/bucket/governed?versionId="+governed, "", bypassGovernance, "false").expectProtected()
	c.do("DELETE", "/bucket/compliant?versionId="+compliant, "", bypass...).expectProtected()
	c.do("DELETE", "/bucket/held?versionId="+held, "", bypass...).expectProtected()
	c.do("DELETE", "/bucket/governed?versionId="+free, "").expect(204, "")

	// In a list, only the locked versions are refused. The marker goes in front of them, and is free.
	refused := c.deleteAll("<Object><Key>held</Key></Object>"+listedKey("governed", governed)+listedKey("held", held)+listedKey("free", free), "AccessDenied,AccessDenied")
	if keys := refused.elements("Key"); !slices.Equal(keys, []string{"held", "free", "governed", "held"}) {
		t.Errorf("the keys in the answer are %q", keys)
	}
	marker := refused.element("DeleteMarkerVersionId")
	c.do("GET", "/bucket/held", "").expect(404, "NoSuchKey")
	c.do("DELETE", "/bucket/held?versionId="+marker, "").expect(204, "")
	c.do("GET", "/bucket/held", "").expect(200, "").expectBody("held")
	c.do("DELETE", "/bucket", "").expect(409, "BucketNotEmpty")

	// An overwrite adds a version, and the lock stays with the older one.
	newer := c.put("/bucket/governed", "newer")
	c.do("HEAD", "/bucket/governed", "").expect(200, "").expectHeaders(lockMode, "")
	c.do("DELETE", "/bucket/governed?versionId="+newer, "").expect(204, "")
	c.do("DELETE", "/bucket/governed?versionId="+governed, "", bypass...).expect(204, "")
	if c.files() != 0 {
		t.Error("the body of a deleted version is left")
	}

	*clock = until.Add(-time.Millisecond)
	c.do("DELETE", "/bucket/compliant?versionId="+compliant, "").expectProtected()
	*clock = until
	c.do("GET", "/bucket/compliant?retention", "").expect(200, "")
	c.do("DELETE", "/bucket/compliant?versionId="+compliant, "").expect(204, "")
	c.do("DELETE", "/bucket/held?versionId="+held, "").expectProtected()
	c.do("PUT", "/bucket/held?legal-hold", legalHold(holdOff)).expect(200, "")
	c.do("DELETE", "/bucket/held?versionId="+held, "").expect(204, "")
	c.do("DELETE", "/bucket", "").expect(204, "")

	// The header means nothing where nothing can be locked, and S3 says so.
	c.do("PUT", "/bucket", "").expect(200, "")
	const inapplicable = bypassGovernance + " is only applicable to Object Lock enabled buckets."
	c.do("DELETE", "/bucket/key", "", bypass...).expectError(400, "InvalidArgument", inapplicable, bypassGovernance)
	c.do("POST", "/bucket?delete", "<Delete/>", bypass...).expectError(400, "InvalidArgument", inapplicable, bypassGovernance)
}

func TestRetention(t *testing.T) {
	c, clock := newLockBucket(t)
	version := c.put("/bucket/key", "body")
	set := func(document string, headers ...string) *answer {
		return c.do("PUT", "/bucket/key?retention", document, headers...)
	}
	expect := func(mode string, until time.Time) {
		t.Helper()
		if found := c.do("GET", "/bucket/key?retention&versionId="+version, "").expect(200, "").expectHeaders(versionID, ""); found.element("Mode") != mode || found.element("RetainUntilDate") != timestamp(until) {
			t.Errorf("unexpected retention %s", found.body)
		}
	}
	const none = "<Retention/>"
	bypass := []string{bypassGovernance, "true"}
	c.do("GET", "/bucket/key?retention", "").expect(404, "NoSuchObjectLockConfiguration")
	set(none).expect(200, "")

	// Without the bypass a retention in governance mode only becomes longer.
	until := clock.Add(10 * day)
	set(retain(governance, until)).expect(200, "")
	set(retain(governance, until.Add(day))).expect(200, "")
	set(retain(governance, until)).expectProtected()
	set(retain(compliance, until.Add(2*day))).expectProtected()
	set(none).expectProtected()
	expect(governance, until.Add(day))
	set(retain(governance, until), bypass...).expect(200, "")
	set(none, bypass...).expect(200, "")
	c.do("GET", "/bucket/key?retention", "").expect(404, "NoSuchObjectLockConfiguration")

	// In compliance mode there is no way around it.
	set(retain(compliance, until)).expect(200, "")
	set(retain(compliance, until.Add(-time.Millisecond)), bypass...).expectProtected()
	set(retain(governance, until.Add(day)), bypass...).expectProtected()
	set(none, bypass...).expectProtected()
	set(retain(compliance, until.Add(day))).expect(200, "")
	expect(compliance, until.Add(day))
	*clock = until.Add(day)
	set(retain(governance, clock.Add(day))).expect(200, "")

	past := set(retain(governance, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)), bypass...).expectError(400, "InvalidArgument", dateHasPassed, "RetainUntilDate")
	if value := past.element("ArgumentValue"); value != "Tue Dec 31 16:00:00 PST 2019" {
		t.Errorf("the date is spelled %s", value)
	}
	for _, malformed := range []string{
		retain("governance", until), "<Retention><Mode>GOVERNANCE</Mode></Retention>", "<Retention><RetainUntilDate>2027-01-01T00:00:00Z</RetainUntilDate></Retention>",
		"<Retention><Mode>GOVERNANCE</Mode><RetainUntilDate>tomorrow</RetainUntilDate></Retention>", "<Retention><Mode>GOVERNANCE</Mode><Days>1</Days></Retention>", "",
	} {
		set(malformed).expect(400, "MalformedXML")
	}
	set("<Retention><EventHold>ON</EventHold></Retention>").expect(501, "NotImplemented")
	expect(governance, clock.Add(day))
}

// Both kinds of lock are asked for in the same way, and find the same obstacles.
func TestLockRequests(t *testing.T) {
	c, clock := newLockBucket(t)
	version := c.put("/bucket/key", "body")
	documents := map[string]string{"retention": retain(governance, clock.Add(day)), "legal-hold": legalHold(holdOn)}
	for name, document := range documents {
		c.do("GET", "/bucket/key?"+name, "").expect(404, "NoSuchObjectLockConfiguration")
		for method, body := range map[string]string{"GET": "", "PUT": document} {
			c.do(method, "/bucket/missing?"+name, body).expect(404, "NoSuchKey")
			c.do(method, "/bucket/key?versionId=null&"+name, body).expect(404, "NoSuchVersion")
			c.do(method, "/bucket/key?versionId=abc&"+name, body).expect(400, "InvalidArgument")
			c.do(method, "/missing/key?"+name, body).expect(404, "NoSuchBucket")
			c.send(c.request(method, "/bucket/key?"+name, body)).expect(403, "AccessDenied")
		}
	}
	for _, malformed := range []string{legalHold("on"), legalHold(""), "<LegalHold/>", "", "<Hold><Status>ON</Status></Hold>"} {
		c.do("PUT", "/bucket/key?legal-hold", malformed).expect(400, "MalformedXML")
	}
	for _, status := range []string{holdOn, holdOff} {
		c.do("PUT", "/bucket/key?legal-hold", legalHold(status)).expect(200, "")
		if found := c.do("GET", "/bucket/key?legal-hold", "").expect(200, "").expectHeaders(versionID, ""); found.element("Status") != status {
			t.Errorf("unexpected legal hold %s", found.body)
		}
		c.do("HEAD", "/bucket/key", "").expect(200, "").expectHeaders(lockHold, status, lockMode, "")
	}

	marker := c.do("DELETE", "/bucket/key", "").expect(204, "").header.Get(versionID)
	c.do("PUT", "/unlocked", "").expect(200, "")
	for name, document := range documents {
		for method, body := range map[string]string{"GET": "", "PUT": document} {
			for _, target := range []string{"/bucket/key?" + name, "/bucket/key?versionId=" + marker + "&" + name} {
				c.do(method, target, body).expect(405, "MethodNotAllowed").expectHeaders(versionID, marker, deleteMarker, "true")
			}
			c.do(method, "/unlocked/missing?"+name, body).expectError(400, "InvalidRequest", "Bucket is missing Object Lock Configuration", "")
		}
		// A version behind the marker can still be locked.
		c.do("PUT", "/bucket/key?versionId="+version+"&"+name, document).expect(200, "").expectHeaders(versionID, version)
	}
}

// Every kind of write can lock what it writes, and otherwise takes the retention of the bucket.
func TestLockedWrites(t *testing.T) {
	c, clock := newLockBucket(t)
	until := clock.Add(day).Truncate(time.Second)
	headers := []string{lockMode, compliance, lockUntil, until.Format(time.RFC3339), lockHold, holdOn}
	c.do("PUT", "/unlocked", "").expect(200, "")
	c.put("/unlocked/source", "body")
	writes := map[string]func(bucket string, headers ...string) *answer{
		"put": func(bucket string, headers ...string) *answer {
			return c.do("PUT", bucket+"/put", "body", append(headers, "x-amz-checksum-sha256", base64Sum("body"))...)
		},
		"copy": func(bucket string, headers ...string) *answer {
			return c.do("PUT", bucket+"/copy", "", append(headers, copySource, "/unlocked/source")...)
		},
		"multipart": func(bucket string, headers ...string) *answer {
			started := c.do("POST", bucket+"/multipart?uploads", "", headers...)
			if started.status != 200 {
				return started
			}
			id := started.element("UploadId")
			etag := c.do("PUT", bucket+"/multipart?partNumber=1&uploadId="+id, "body").expect(200, "").header.Get("ETag")
			return c.do("POST", bucket+"/multipart?uploadId="+id, "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"+etag+"</ETag></Part></CompleteMultipartUpload>")
		},
	}
	c.do("PUT", "/bucket?object-lock", rule("<Mode>GOVERNANCE</Mode><Years>1</Years>")).expect(200, "")
	for name, write := range writes {
		write("/bucket", headers...).expect(200, "")
		c.do("HEAD", "/bucket/"+name, "").expect(200, "").expectHeaders(lockMode, compliance, lockUntil, "2026-12-24T10:00:00Z", lockHold, holdOn)
		c.do("DELETE", "/bucket/"+name+"?versionId="+c.do("HEAD", "/bucket/"+name, "").header.Get(versionID), "", bypassGovernance, "true").expectProtected()
		write("/bucket").expect(200, "")
		c.do("GET", "/bucket/"+name, "").expect(200, "").expectBody("body").expectHeaders(lockMode, governance, lockUntil, "2027-12-23T10:00:00.250Z", lockHold, "")
		write("/bucket", lockHold, holdOff).expect(200, "")
		c.do("HEAD", "/bucket/"+name, "").expect(200, "").expectHeaders(lockMode, governance, lockHold, holdOff)

		const both = lockUntil + " and " + lockMode + " must both be supplied"
		for _, bucket := range []string{"/bucket", "/unlocked"} {
			write(bucket, lockMode, governance).expectError(400, "InvalidArgument", both, lockUntil)
			write(bucket, lockUntil, "tomorrow", lockHold, holdOn).expectError(400, "InvalidArgument", both, lockMode)
			write(bucket, lockMode, "governance", lockUntil, "tomorrow").expectError(400, "InvalidArgument", "Unknown wormMode directive.", lockMode)
			write(bucket, lockMode, governance, lockUntil, "tomorrow").expectError(400, "InvalidArgument", "The retain until date must be provided in ISO 8601 format", lockUntil)
			write(bucket, lockMode, governance, lockUntil, "2020-01-01T00:00:00Z").expectError(400, "InvalidArgument", dateHasPassed, lockUntil)
			write(bucket, lockHold, "on").expectError(400, "InvalidArgument", "Legal Hold must be either of 'ON' or 'OFF'", lockHold)
			write(bucket, "x-amz-storage-class", "FAST", lockHold, "on").expect(400, "InvalidStorageClass")
		}
		write("/unlocked", headers...).expectError(400, "InvalidRequest", "Bucket is missing ObjectLockConfiguration", "")
		write("/unlocked", lockHold, holdOff).expect(400, "InvalidRequest")
	}
	// A copy takes nothing from the lock of its source.
	c.do("PUT", "/unlocked/copy", "", copySource, "/bucket/put").expect(200, "")
	c.do("HEAD", "/unlocked/copy", "").expect(200, "").expectHeaders(lockMode, "")

	// The body of a locked upload must be summed up, by whichever means.
	retention := headers[:4]
	c.do("PUT", "/bucket/bare", "body", retention...).expect(400, "InvalidRequest")
	c.do("PUT", "/unlocked/bare", "body", lockHold, "on", "Content-MD5", "AAAA").expect(400, "InvalidDigest")
	c.do("GET", "/bucket/bare", "").expect(404, "NoSuchKey")
	c.do("PUT", "/bucket/bare", "body", append(retention, "Content-MD5", "hBotaJrYa9FhFEdFPCLG/A==")...).expect(200, "")
	c.do("PUT", "/bucket/bare", "body", lockHold, holdOn).expect(200, "")

	fields := []string{"key", "form", lockMode, governance, lockUntil, until.Format(time.RFC3339), lockHold, holdOn, "file/a", "body"}
	policy := encodePolicy(time.Now().Add(time.Hour), `{"bucket": "bucket"}, {"key": "form"}, {"`+lockMode+`": "GOVERNANCE"}, ["starts-with", "$`+lockUntil+`", ""], {"`+lockHold+`": "ON"}`+signatureConditions)
	c.upload(signForm(pair, policy, fields...)...).expect(204, "")
	c.do("HEAD", "/bucket/form", "").expect(200, "").expectHeaders(lockMode, governance, lockUntil, "2026-12-24T10:00:00Z", lockHold, holdOn)
}

// Everyone may write to an open bucket and read from it, but neither sets a lock nor learns of one.
func TestLocksWithoutSignature(t *testing.T) {
	c, _ := newLockBucket(t)
	c.do("PUT", "/bucket?acl", "", "x-amz-acl", "public-read-write").expect(200, "")
	version := c.put("/bucket/key", "body", "x-amz-acl", "public-read", lockHold, holdOn)
	c.send(c.request("GET", "/bucket/key", "")).expect(200, "").expectBody("body").expectHeaders(lockHold, "")
	c.send(c.request("PUT", "/bucket/other", "body", lockHold, holdOn)).expect(403, "AccessDenied")
	c.send(c.request("PUT", "/bucket/other", "body")).expect(200, "")
	c.send(c.request("DELETE", "/bucket/key?versionId="+version, "")).expect(403, "AccessDenied")
	c.send(c.request("DELETE", "/bucket/key", "")).expect(204, "")
	c.do("GET", "/bucket/key?versionId="+version, "").expect(200, "").expectBody("body").expectHeaders(lockHold, holdOn)
}

// Of a lock and a deletion at the same moment, one must see the other.
func TestLocksAndDeletionsAtOnce(t *testing.T) {
	c, _ := newLockBucket(t)
	for range 50 {
		version := c.put("/bucket/key", "body")
		target := "/bucket/key?versionId=" + version
		var held, deleted *answer
		var both sync.WaitGroup
		both.Go(func() { held = c.do("PUT", target+"&legal-hold", legalHold(holdOn)) })
		both.Go(func() { deleted = c.do("DELETE", target, "") })
		both.Wait()
		if held.status == 200 == (deleted.status == 204) {
			t.Fatalf("the hold was answered with %d and the deletion with %d", held.status, deleted.status)
		}
	}
}
