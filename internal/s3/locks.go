package s3

import (
	"encoding/xml"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	governance = "GOVERNANCE"
	compliance = "COMPLIANCE"
	holdOn     = "ON"
	holdOff    = "OFF"

	lockMode         = "x-amz-object-lock-mode"
	lockUntil        = "x-amz-object-lock-retain-until-date"
	lockHold         = "x-amz-object-lock-legal-hold"
	bypassGovernance = "x-amz-bypass-governance-retention"

	maxLockYears = 100
	daysPerYear  = 365 // S3 does not count leap days.

	dateHasPassed = "The retain until date must be in the future!"
)

func init() {
	serve("GetObjectLockConfiguration", getLockConfiguration)
	serve("PutObjectLockConfiguration", putLockConfiguration)
	serve("GetObjectRetention", getRetention, "versionId")
	serve("PutObjectRetention", putRetention, "versionId", bypassGovernance)
	serve("GetObjectLegalHold", getLegalHold, "versionId")
	serve("PutObjectLegalHold", putLegalHold, "versionId")
	for _, name := range []string{"PutObject", "CopyObject", "CreateMultipartUpload"} {
		accept(name, lockMode, lockUntil, lockHold)
	}
	accept("DeleteObject", bypassGovernance)
	accept("DeleteObjects", bypassGovernance)
	onRead(showLock)
}

// lock is what protects a version against deletion.
type lock struct {
	Mode        string // GOVERNANCE, COMPLIANCE, or empty without a retention
	RetainUntil time.Time
	LegalHold   string // ON, OFF, or empty in a version that never had one
}

func isLockMode(mode string) bool { return mode == governance || mode == compliance }

func isLegalHold(status string) bool { return status == holdOn || status == holdOff }

// retains reports whether the retention still counts, which a request may bypass in governance mode.
func (l lock) retains(now time.Time, bypass bool) bool {
	return l.RetainUntil.After(now) && !(bypass && l.Mode == governance)
}

func protectedByLock() error {
	return fail(http.StatusForbidden, "AccessDenied", "Access Denied because object protected by object lock.")
}

// lockConfiguration is what a bucket with object lock has: perhaps a retention for each new version.
type lockConfiguration struct {
	ObjectLockEnabled string
	Rule              *lockRule
	Unknown           unknown `xml:",any"`
}

type lockRule struct {
	DefaultRetention *defaultRetention
	Unknown          unknown `xml:",any"`
}

type defaultRetention struct {
	Mode             string
	Days, Years      *int
	DefaultEventHold *struct{}
	Unknown          unknown `xml:",any"`
}

func (l lockConfiguration) check() error {
	if l.ObjectLockEnabled != "Enabled" || l.Unknown != nil {
		return malformedXML()
	}
	if l.Rule == nil {
		return nil
	}
	wanted := l.Rule.DefaultRetention
	switch {
	case wanted == nil, l.Rule.Unknown != nil, wanted.Unknown != nil, !isLockMode(wanted.Mode), wanted.Days != nil && wanted.Years != nil:
		return malformedXML()
	case wanted.DefaultEventHold != nil:
		return unsupported("DefaultEventHold in PutObjectLockConfiguration")
	case wanted.Days != nil:
		return checkPeriod("Days", *wanted.Days, maxLockYears*daysPerYear)
	case wanted.Years != nil:
		return checkPeriod("Years", *wanted.Years, maxLockYears)
	}
	return badRequest("InvalidRequest", "DefaultRetention must specify a fixed retention (Days or Years) or a DefaultEventHold.")
}

func checkPeriod(unit string, period, limit int) error {
	if period < 1 {
		return invalidArgument("Default retention period must be a positive integer value.", unit, strconv.Itoa(period))
	}
	if period > limit {
		return invalidArgument("Default retention period must be at most "+strconv.Itoa(limit)+" "+strings.ToLower(unit)+".", unit, strconv.Itoa(period))
	}
	return nil
}

func (r *defaultRetention) period() time.Duration {
	const day = 24 * time.Hour
	if r.Years != nil {
		return time.Duration(*r.Years) * daysPerYear * day
	}
	return time.Duration(*r.Days) * day
}

// lockConfiguration is nil in a bucket without object lock.
func (b *bucket) lockConfiguration() *lockConfiguration {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	return b.locks
}

// setLock turns object lock on for good, or changes the retention of new versions.
func (b *bucket) setLock(wanted *lockConfiguration) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if b.versioning.Status != versioningEnabled {
		return fail(http.StatusConflict, "InvalidBucketState", "Versioning must be 'Enabled' on the bucket to apply a Object Lock configuration")
	}
	b.locks = wanted
	return nil
}

func getLockConfiguration(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	found := bucket.lockConfiguration()
	if found == nil {
		return fail(http.StatusNotFound, "ObjectLockConfigurationNotFoundError", "Object Lock configuration does not exist for this bucket", "BucketName", bucket.name)
	}
	return c.write(struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ObjectLockConfiguration"`
		lockConfiguration
	}{lockConfiguration: *found})
}

func putLockConfiguration(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	var wanted struct {
		XMLName xml.Name `xml:"ObjectLockConfiguration"`
		lockConfiguration
	}
	if _, err := c.document(&wanted); err != nil {
		return err
	}
	if err := wanted.check(); err != nil {
		return err
	}
	if err := bucket.setLock(&wanted.lockConfiguration); err != nil {
		return err
	}
	c.begin(http.StatusOK)
	return nil
}

// readLock takes the lock that a write asks for, or the retention that the bucket gives to each new
// version.
func (c *call) readLock(written *object) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	configuration, now := bucket.lockConfiguration(), c.server.now()
	if c.header(lockMode)+c.header(lockUntil)+c.header(lockHold) != "" {
		isSummed, err := c.isSummed()
		if err != nil {
			return err
		}
		if written.Lock, err = c.headerLock(now); err != nil {
			return err
		}
		if configuration == nil {
			return badRequest("InvalidRequest", "Bucket is missing ObjectLockConfiguration")
		}
		// A browser form is a PutObject too, but the browser cannot sum up the file.
		if isPut := c.operation.name == "PutObject" && c.request.Method == http.MethodPut; isPut && written.Lock.Mode != "" && !isSummed {
			return badRequest("InvalidRequest", "Content-MD5 OR x-amz-checksum- HTTP header is required for Put Object requests with Object Lock parameters")
		}
	}
	if written.Lock.Mode == "" && configuration != nil && configuration.Rule != nil {
		standard := configuration.Rule.DefaultRetention
		written.Lock.Mode, written.Lock.RetainUntil = standard.Mode, now.Add(standard.period()).Truncate(time.Millisecond)
	}
	return nil
}

// isSummed reports whether the client says what the sum of the body is.
func (c *call) isSummed() (bool, error) {
	claimedMD5, err := c.claimedMD5()
	if err != nil {
		return false, err
	}
	claimed, err := c.claimedChecksum()
	return claimedMD5 != nil || claimed.algorithm != nil, err
}

func (c *call) headerLock(now time.Time) (lock, error) {
	// An ACL that lets everyone write does not let them lock.
	if c.signature.accessKey == "" {
		return lock{}, accessDenied()
	}
	mode, until, hold := c.header(lockMode), c.header(lockUntil), c.header(lockHold)
	wanted := lock{Mode: mode, LegalHold: hold}
	if (mode == "") != (until == "") {
		missing := lockMode
		if until == "" {
			missing = lockUntil
		}
		return wanted, badRequest("InvalidArgument", lockUntil+" and "+lockMode+" must both be supplied", "ArgumentName", missing)
	}
	if mode != "" {
		if !isLockMode(mode) {
			return wanted, invalidArgument("Unknown wormMode directive.", lockMode, mode)
		}
		date, err := time.Parse(time.RFC3339, until)
		if err != nil {
			return wanted, invalidArgument("The retain until date must be provided in ISO 8601 format", lockUntil, until)
		}
		if !date.After(now) {
			return wanted, invalidArgument(dateHasPassed, lockUntil, until)
		}
		wanted.RetainUntil = date.Truncate(time.Millisecond)
	}
	if hold != "" && !isLegalHold(hold) {
		return wanted, invalidArgument("Legal Hold must be either of 'ON' or 'OFF'", lockHold, hold)
	}
	return wanted, nil
}

// showLock describes the lock to whoever signs. No ACL gives the permission to see it.
func showLock(c *call, found *object) {
	if c.signature.accessKey == "" {
		return
	}
	if found.Lock.Mode != "" {
		c.set(lockMode, found.Lock.Mode)
		c.set(lockUntil, strings.Replace(timestamp(found.Lock.RetainUntil), ".000Z", "Z", 1))
	}
	if found.Lock.LegalHold != "" {
		c.set(lockHold, found.Lock.LegalHold)
	}
}

// requireLock refuses a request about the lock of a version in a bucket without object lock. S3 looks
// at the form of the version's id before, and at the key after that.
func (c *call) requireLock() error {
	if _, err := c.version(); err != nil {
		return err
	}
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	if bucket.lockConfiguration() == nil {
		return badRequest("InvalidRequest", "Bucket is missing Object Lock Configuration")
	}
	return nil
}

// findLock returns the lock of the version that the request names. Unlike in other reads, the answer
// does not name the version.
func (c *call) findLock() (lock, error) {
	if err := c.requireLock(); err != nil {
		return lock{}, err
	}
	found, _, err := c.find()
	if err != nil {
		return lock{}, err
	}
	delete(c.answer.Header(), versionID)
	return found.Lock, nil
}

func neverLocked() error {
	return fail(http.StatusNotFound, "NoSuchObjectLockConfiguration", "The specified object does not have a ObjectLock configuration")
}

func getRetention(c *call) error {
	found, err := c.findLock()
	if err != nil {
		return err
	}
	if found.Mode == "" {
		return neverLocked()
	}
	return c.write(struct {
		XMLName         xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ Retention"`
		Mode            string
		RetainUntilDate string
	}{Mode: found.Mode, RetainUntilDate: timestamp(found.RetainUntil)})
}

func putRetention(c *call) error {
	now, bypass := c.server.now(), c.bypasses()
	wanted, err := c.documentRetention(now)
	if err != nil {
		return err
	}
	if err := c.requireLock(); err != nil {
		return err
	}
	mayReplace := func(found *object) error {
		isLonger := wanted.Mode == found.Lock.Mode && !wanted.RetainUntil.Before(found.Lock.RetainUntil)
		if found.Lock.retains(now, bypass) && !isLonger {
			return protectedByLock()
		}
		return nil
	}
	if err := c.change(mayReplace, func(changed *object) {
		changed.Lock.Mode, changed.Lock.RetainUntil = wanted.Mode, wanted.RetainUntil
	}); err != nil {
		return err
	}
	c.begin(http.StatusOK)
	return nil
}

// documentRetention reads the retention in the body. An empty document takes the retention away.
func (c *call) documentRetention(now time.Time) (lock, error) {
	var sent struct {
		XMLName                      xml.Name `xml:"Retention"`
		Mode, RetainUntilDate        *string
		EventHold, EventHoldDuration *struct{}
		Unknown                      unknown `xml:",any"`
	}
	found, err := c.document(&sent)
	if err != nil {
		return lock{}, err
	}
	switch {
	case !found, sent.Unknown != nil:
		return lock{}, malformedXML()
	case sent.EventHold != nil || sent.EventHoldDuration != nil:
		return lock{}, unsupported("EventHold in PutObjectRetention")
	case sent.Mode == nil && sent.RetainUntilDate == nil:
		return lock{}, nil
	case sent.Mode == nil || sent.RetainUntilDate == nil || !isLockMode(*sent.Mode):
		return lock{}, malformedXML()
	}
	until, err := time.Parse(time.RFC3339, *sent.RetainUntilDate)
	if err != nil {
		return lock{}, malformedXML()
	}
	if !until.After(now) {
		return lock{}, invalidArgument(dateHasPassed, "RetainUntilDate", spellDate(until))
	}
	return lock{Mode: *sent.Mode, RetainUntil: until.Truncate(time.Millisecond)}, nil
}

// spellDate writes a date as S3 does in the only error that repeats one from a document: as Java
// prints it in Seattle.
func spellDate(date time.Time) string {
	if seattle, err := time.LoadLocation("America/Los_Angeles"); err == nil {
		date = date.In(seattle)
	}
	return date.Format("Mon Jan 02 15:04:05 MST 2006")
}

func getLegalHold(c *call) error {
	found, err := c.findLock()
	if err != nil {
		return err
	}
	if found.LegalHold == "" {
		return neverLocked()
	}
	return c.write(struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LegalHold"`
		Status  string
	}{Status: found.LegalHold})
}

func putLegalHold(c *call) error {
	var wanted struct {
		XMLName xml.Name `xml:"LegalHold"`
		Status  string
		Unknown unknown `xml:",any"`
	}
	if _, err := c.document(&wanted); err != nil {
		return err
	}
	if !isLegalHold(wanted.Status) || wanted.Unknown != nil {
		return malformedXML()
	}
	if err := c.requireLock(); err != nil {
		return err
	}
	if err := c.change(always, func(changed *object) { changed.Lock.LegalHold = wanted.Status }); err != nil {
		return err
	}
	c.begin(http.StatusOK)
	return nil
}

func (c *call) bypasses() bool { return strings.EqualFold(c.header(bypassGovernance), "true") }

// checkBypass refuses the header of a deletion in a bucket where nothing can be locked.
func (c *call) checkBypass(bucket *bucket) error {
	if c.header(bypassGovernance) != "" && bucket.lockConfiguration() == nil {
		return badRequest("InvalidArgument", bypassGovernance+" is only applicable to Object Lock enabled buckets.", "ArgumentName", bypassGovernance)
	}
	return nil
}

// ifUnlocked is the condition for the deletion of a version for good. A delete marker has no lock.
func (c *call) ifUnlocked() condition {
	now, bypass := c.server.now(), c.bypasses()
	return func(found *object) error {
		if found != nil && (found.Lock.LegalHold == holdOn || found.Lock.retains(now, bypass)) {
			return protectedByLock()
		}
		return nil
	}
}
