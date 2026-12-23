package s3

import (
	"cmp"
	"crypto/rand"
	"encoding/xml"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	minimumSize          = "x-amz-transition-default-minimum-object-size"
	maxLifecycleRules    = 1000
	maxNewerVersions     = 100
	maxFilterSize        = 1000 << 40
	defaultMinimumObject = "all_storage_classes_128K"
)

var (
	minimumSizes = []string{defaultMinimumObject, "varies_by_storage_class"}

	// colder holds the storage classes to which a rule can move an object. It moves only down this list.
	colder = []string{"STANDARD_IA", "INTELLIGENT_TIERING", "ONEZONE_IA", "GLACIER_IR", "GLACIER", "DEEP_ARCHIVE"}

	// minimumStay holds the days that an object must spend in a class before the next move.
	minimumStay = map[string]int32{"STANDARD_IA": 30, "ONEZONE_IA": 30, "GLACIER_IR": 90, "GLACIER": 90}
)

// lifecycle is kept and given back, and nothing more: no object expires or moves. S3 acts on its rules
// about once a day, for which no test waits.
type lifecycle struct {
	rules       []lifecycleRule
	minimumSize string
}

// lifecycleRule and the types below it follow S3's own document and its order.
type lifecycleRule struct {
	ID                             *text
	Prefix                         *text // the old form of the filter
	Filter                         *lifecycleFilter
	Status                         string
	Transition                     []transition
	Expiration                     *expiration
	NoncurrentVersionTransition    []noncurrentTransition
	NoncurrentVersionExpiration    *noncurrentExpiration
	AbortIncompleteMultipartUpload *struct{ DaysAfterInitiation int32 }
}

type lifecycleFilter struct {
	conditions
	And *conditions
}

type conditions struct {
	Prefix                *text
	Tag                   []tag
	ObjectSizeGreaterThan *int64
	ObjectSizeLessThan    *int64
}

type transition struct {
	Date         *date
	Days         *int32
	StorageClass string
}

type expiration struct {
	Date                      *date
	Days                      *int32
	ExpiredObjectDeleteMarker *bool
}

type noncurrentTransition struct {
	NoncurrentDays          int32
	StorageClass            string
	NewerNoncurrentVersions *int32
}

type noncurrentExpiration struct {
	NoncurrentDays          int32
	NewerNoncurrentVersions *int32
}

// date is a time in a rule, which may come without the time of day.
type date struct{ time.Time }

func (d *date) UnmarshalText(sent []byte) (err error) {
	if d.Time, err = time.Parse(time.RFC3339, string(sent)); err != nil {
		d.Time, err = time.Parse(time.DateOnly, string(sent))
	}
	return err
}

func (d date) MarshalText() ([]byte, error) { return []byte(timestamp(d.Time)), nil }

// inPacific is the date in the local time of S3, in which some of its errors show one.
func (d date) inPacific() time.Time {
	zone, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		return d.UTC() // This machine knows no time zones.
	}
	return d.In(zone)
}

func init() {
	serve("GetBucketLifecycleConfiguration", getBucketLifecycle)
	serve("PutBucketLifecycleConfiguration", putBucketLifecycle, minimumSize)
	serve("DeleteBucketLifecycle", deleteBucketLifecycle)
}

func getBucketLifecycle(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	found := readSetting(bucket, &bucket.lifecycle)
	if found == nil {
		return fail(http.StatusNotFound, "NoSuchLifecycleConfiguration", "The lifecycle configuration does not exist", "BucketName", c.bucket)
	}
	c.set(minimumSize, found.minimumSize)
	return c.write(struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LifecycleConfiguration"`
		Rule    []lifecycleRule
	}{Rule: found.rules})
}

func putBucketLifecycle(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	var sent struct {
		XMLName xml.Name `xml:"LifecycleConfiguration"`
		Rule    []lifecycleRule
	}
	if err := needed(c.exactDocument(&sent)); err != nil {
		return err
	}
	if len(sent.Rule) == 0 || len(sent.Rule) > maxLifecycleRules || !allOf(sent.Rule, (*lifecycleRule).isValid) {
		return malformedXML()
	}
	wanted := &lifecycle{sent.Rule, defaultMinimumObject}
	if sizes := c.headers.Values(minimumSize); len(sizes) > 0 {
		at := slices.IndexFunc(minimumSizes, func(known string) bool { return strings.EqualFold(known, sizes[0]) })
		if at < 0 {
			return badRequest("InvalidRequest", "Invalid TransitionDefaultMinimumObjectSize found: "+sizes[0])
		}
		wanted.minimumSize = minimumSizes[at]
	}
	if err := wanted.check(); err != nil {
		return err
	}
	writeSetting(bucket, &bucket.lifecycle, wanted)
	c.set(minimumSize, wanted.minimumSize)
	c.begin(http.StatusOK)
	return nil
}

func deleteBucketLifecycle(c *call) error {
	bucket, err := c.server.store.bucket(c.bucket)
	if err != nil {
		return err
	}
	writeSetting(bucket, &bucket.lifecycle, nil)
	c.begin(http.StatusNoContent)
	return nil
}

func allOf[T any](all []T, fits func(*T) bool) bool {
	for i := range all {
		if !fits(&all[i]) {
			return false
		}
	}
	return true
}

// given counts the elements that are there.
func given(elements ...bool) (sum int) {
	for _, one := range elements {
		if one {
			sum++
		}
	}
	return sum
}

// isValid tells whether a rule has the form of S3's document. What it says is checked later.
func (r *lifecycleRule) isValid() bool {
	if r.Status != "Enabled" && r.Status != "Disabled" || given(r.Prefix != nil, r.Filter != nil) != 1 {
		return false
	}
	if filter := r.Filter; filter != nil && (filter.count()+given(filter.And != nil) > 1 || filter.And != nil && filter.And.count() < 2) {
		return false
	}
	if end := r.Expiration; end != nil && given(end.Date != nil, end.Days != nil, end.ExpiredObjectDeleteMarker != nil) != 1 {
		return false
	}
	return allOf(r.Transition, func(move *transition) bool {
		return given(move.Date != nil, move.Days != nil) == 1 && slices.Contains(colder, move.StorageClass)
	}) && allOf(r.NoncurrentVersionTransition, func(move *noncurrentTransition) bool {
		return slices.Contains(colder, move.StorageClass)
	})
}

func (c *conditions) count() int {
	return len(c.Tag) + given(c.Prefix != nil, c.ObjectSizeGreaterThan != nil, c.ObjectSizeLessThan != nil)
}

// check refuses the rules that contradict themselves or each other, in the words of S3. A rule
// without a name gets one.
func (l *lifecycle) check() error {
	names := map[text]bool{}
	for i := range l.rules {
		rule := &l.rules[i]
		if rule.ID == nil || *rule.ID == "" {
			name := text(rand.Text())
			rule.ID = &name
		}
		if len(*rule.ID) > maxRuleID {
			return invalidArgument(fmt.Sprintf("ID length should not exceed allowed limit of %d", maxRuleID), "ID", string(*rule.ID))
		}
		if names[*rule.ID] {
			return invalidArgument("Rule ID must be unique. Found same ID for more than one rule", "ID", string(*rule.ID))
		}
		names[*rule.ID] = true
		if err := cmp.Or(rule.checkNumbers(), rule.checkOrder(), rule.checkFilter()); err != nil {
			return err
		}
	}
	return nil
}

func invalidRule(format string, values ...any) error {
	return badRequest("InvalidRequest", fmt.Sprintf(format, values...))
}

// wanted returns what the filter of the rule asks for, in either of its forms.
func (r *lifecycleRule) wanted() conditions {
	switch {
	case r.Filter == nil:
		return conditions{}
	case r.Filter.And != nil:
		return *r.Filter.And
	default:
		return r.Filter.conditions
	}
}

func (r *lifecycleRule) checkFilter() error {
	wanted := r.wanted()
	for i, one := range wanted.Tag {
		switch {
		case one.Key == "" || utf8.RuneCountInString(one.Key) > maxTagKey:
			return invalidRule("A Tag's Key must be a length between 1 and %d.", maxTagKey)
		case utf8.RuneCountInString(one.Value) > maxTagValue:
			return invalidRule("A Tag's Value must be a length between 0 and %d.", maxTagValue)
		case hasTag(wanted.Tag[:i], one.Key):
			return invalidRule("Duplicate Tag Keys are not allowed.")
		}
	}
	larger, smaller := wanted.ObjectSizeGreaterThan, wanted.ObjectSizeLessThan
	hasSize := larger != nil || smaller != nil
	endsUploads := r.AbortIncompleteMultipartUpload != nil
	endsMarkers := r.Expiration != nil && r.Expiration.ExpiredObjectDeleteMarker != nil
	switch {
	case larger != nil && (*larger < 0 || *larger > maxFilterSize):
		return invalidRule("'ObjectSizeGreaterThan' should be between 0 and %d.", maxFilterSize)
	case smaller != nil && (*smaller < 1 || *smaller > maxFilterSize+1): // S3 takes one more than it says.
		return invalidRule("'ObjectSizeLessThan' should be between 1 and %d.", maxFilterSize)
	case larger != nil && smaller != nil && *smaller <= *larger:
		return invalidRule("'ObjectSizeLessThan' has to be a value greater than 'ObjectSizeGreaterThan'.")
	case endsUploads && len(wanted.Tag) > 0:
		return invalidRule("AbortIncompleteMultipartUpload cannot be specified with Tags.")
	case endsUploads && hasSize:
		return invalidRule("AbortIncompleteMultipartUpload cannot be specified with Object Size.")
	case endsMarkers && len(wanted.Tag) > 0:
		return invalidRule("ExpiredObjectDeleteMarker cannot be specified with Tags.")
	case endsMarkers && hasSize:
		return invalidRule("ExpiredObjectDeleteMarker cannot be specified with Object Size.")
	}
	return nil
}

// checkNumbers looks at each number and date by itself.
func (r *lifecycleRule) checkNumbers() error {
	if len(r.Transition)+len(r.NoncurrentVersionTransition)+given(r.Expiration != nil, r.NoncurrentVersionExpiration != nil, r.AbortIncompleteMultipartUpload != nil) == 0 {
		return invalidRule("At least one action needs to be specified in a rule")
	}
	var found []error
	within := func(value *int32, least, most int32, name, rule string) {
		if value != nil && (*value < least || *value > most) {
			found = append(found, invalidArgument("'"+name+"' "+rule, name, strconv.Itoa(int(*value))))
		}
	}
	atMidnight := func(when *date) {
		if when != nil && !when.Equal(when.Truncate(24*time.Hour)) {
			found = append(found, invalidArgument("'Date' must be at midnight GMT", "Date", when.inPacific().Format("Mon Jan 02 15:04:05 MST 2006")))
		}
	}
	const days, newer, newerRule = "NoncurrentDays", "NewerNoncurrentVersions", "must be a positive integer and not exceed 100"
	for _, move := range r.Transition {
		atMidnight(move.Date)
		within(move.Days, 0, math.MaxInt32, "Days", "in Transition action must be nonnegative")
	}
	if end := r.Expiration; end != nil {
		atMidnight(end.Date)
		within(end.Days, 1, math.MaxInt32, "Days", "for Expiration action must be a positive integer")
	}
	for _, move := range r.NoncurrentVersionTransition {
		within(&move.NoncurrentDays, 0, math.MaxInt32, days, "in NoncurrentVersionTransition action must be nonnegative")
		within(move.NewerNoncurrentVersions, 1, maxNewerVersions, newer, "for NoncurrentVersionTransition action "+newerRule)
	}
	if end := r.NoncurrentVersionExpiration; end != nil {
		within(&end.NoncurrentDays, 1, math.MaxInt32, days, "for NoncurrentVersionExpiration action must be a positive integer")
		within(end.NewerNoncurrentVersions, 1, maxNewerVersions, newer, "for NoncurrentVersionExpiration action "+newerRule)
	}
	if end := r.AbortIncompleteMultipartUpload; end != nil {
		within(&end.DaysAfterInitiation, 1, math.MaxInt32, "DaysAfterInitiation", "for AbortIncompleteMultipartUpload action must be a positive integer")
	}
	return cmp.Or(found...)
}

// move is a step to another storage class, of current or of noncurrent versions.
type move struct {
	action, unit string // as the errors call them
	class        string
	days         int32
	date         *date // in place of the days
}

// checkOrder looks at how the actions of the rule follow each other.
func (r *lifecycleRule) checkOrder() error {
	subject := r.subject()
	var moves, noncurrent []move
	for _, one := range r.Transition {
		next := move{action: "Transition", unit: "Days", class: one.StorageClass, date: one.Date}
		if one.Days != nil {
			next.days = *one.Days
		}
		moves = append(moves, next)
	}
	for _, one := range r.NoncurrentVersionTransition {
		noncurrent = append(noncurrent, move{action: "NoncurrentVersionTransition", unit: "NoncurrentDays", class: one.StorageClass, days: one.NoncurrentDays})
	}
	if err := cmp.Or(checkMoves(moves, subject), checkMoves(noncurrent, subject)); err != nil {
		return err
	}
	if end := r.Expiration; end != nil && end.ExpiredObjectDeleteMarker == nil {
		for _, one := range moves {
			switch {
			case (one.date == nil) != (end.Date == nil):
				return invalidRule("Found mixed 'Date' and 'Days' based Expiration and Transition actions in lifecycle rule for %s", subject)
			case end.Date != nil && !end.Date.After(one.date.Time):
				return invalidArgument("'Date' in the Expiration action for "+subject+" must be later than 'Date' in the Transition action",
					"Date", strconv.FormatInt(end.Date.UnixMilli(), 10))
			case end.Days != nil && *end.Days <= one.days:
				return invalidArgument("'Days' in the Expiration action for "+subject+" must be greater than 'Days' in the Transition action",
					"Days", strconv.Itoa(int(*end.Days)))
			}
		}
	}
	if end := r.NoncurrentVersionExpiration; end != nil {
		for _, one := range noncurrent {
			if end.NoncurrentDays <= one.days {
				return invalidArgument("'NoncurrentDays' in the NoncurrentVersionExpiration action for "+subject+
					" must be greater than 'NoncurrentDays' in the NoncurrentVersionTransition action", one.unit, strconv.Itoa(int(end.NoncurrentDays)))
			}
		}
	}
	return nil
}

func checkMoves(moves []move, subject string) error {
	for i, second := range moves {
		for _, first := range moves[:i] {
			if err := checkPair(first, second, subject); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkPair(from, to move, subject string) error {
	if slices.Index(colder, from.class) > slices.Index(colder, to.class) {
		from, to = to, from
	}
	tooEarly := func(unit, value string) error {
		return invalidArgument(fmt.Sprintf("'%[1]s' in the '%[2]s' action for StorageClass '%[3]s' for %[4]s must be greater than '%[1]s' in the '%[2]s' action for StorageClass '%[5]s' for %[4]s",
			unit, to.action, to.class, subject, from.class), unit, value)
	}
	stay := minimumStay[from.class]
	switch {
	case (from.date == nil) != (to.date == nil):
		return invalidRule("Found mixed 'Date' and 'Days' based %s actions in lifecycle rule for %s", to.action, subject)
	case from.class == to.class:
		return invalidRule("'StorageClass' must be different for '%s' actions in same 'Rule' with %s", to.action, subject)
	case to.date != nil && !to.date.After(from.date.Time):
		return tooEarly("Date", to.date.inPacific().Format(timestampFormat))
	case to.date != nil:
		return nil
	case to.days <= from.days && to.unit == "Days": // Only here S3 names the number of the other class.
		return tooEarly(to.unit, strconv.Itoa(int(from.days)))
	case to.days <= from.days:
		return tooEarly(to.unit, strconv.Itoa(int(to.days)))
	case to.days-from.days < stay:
		return invalidArgument(fmt.Sprintf("'%s' in the '%s' action for StorageClass '%s' for %s must be %d days more than '%[4]s' in the '%[2]s' action for StorageClass '%[6]s'",
			to.unit, to.action, to.class, subject, stay, from.class), to.unit, strconv.Itoa(int(to.days)))
	}
	return nil
}

// subject is how the errors describe the objects of the rule.
func (r *lifecycleRule) subject() string {
	if r.Filter == nil {
		return "prefix '" + string(*r.Prefix) + "'"
	}
	var parts []string
	wanted := r.wanted()
	if wanted.Prefix != nil {
		parts = append(parts, "prefix="+string(*wanted.Prefix))
	}
	for _, one := range wanted.Tag {
		parts = append(parts, "tag: key="+one.Key+", value="+one.Value)
	}
	if size := wanted.ObjectSizeGreaterThan; size != nil {
		parts = append(parts, "objectsizegreaterthan="+strconv.FormatInt(*size, 10))
	}
	if size := wanted.ObjectSizeLessThan; size != nil {
		parts = append(parts, "objectsizelessthan="+strconv.FormatInt(*size, 10))
	}
	return "filter '(" + strings.Join(parts, " and ") + ")'"
}
