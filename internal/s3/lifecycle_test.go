package s3

import (
	"fmt"
	"strings"
	"testing"
)

func lifecycleDocument(rules ...string) string {
	return `<LifecycleConfiguration xmlns="` + namespace + `"><Rule>` + strings.Join(rules, "</Rule><Rule>") + "</Rule></LifecycleConfiguration>"
}

// ruleOf is an enabled rule with a filter and actions.
func ruleOf(id, filter, actions string) string {
	return "<ID>" + id + "</ID><Filter>" + filter + "</Filter><Status>Enabled</Status>" + actions
}

func moveAfter(days int, class string) string {
	return fmt.Sprintf("<Transition><Days>%d</Days><StorageClass>%s</StorageClass></Transition>", days, class)
}

func moveOn(day, class string) string {
	return "<Transition><Date>" + day + "</Date><StorageClass>" + class + "</StorageClass></Transition>"
}

func moveNoncurrent(days int, class string) string {
	return fmt.Sprintf("<NoncurrentVersionTransition><NoncurrentDays>%d</NoncurrentDays><StorageClass>%s</StorageClass></NoncurrentVersionTransition>", days, class)
}

func expireAfter(days int) string {
	return fmt.Sprintf("<Expiration><Days>%d</Days></Expiration>", days)
}
func expireOn(day string) string { return "<Expiration><Date>" + day + "</Date></Expiration>" }

const (
	logs      = "<Prefix>logs/</Prefix>"
	coldTag   = "<Tag><Key>tier</Key><Value>cold</Value></Tag>"
	endUpload = "<AbortIncompleteMultipartUpload><DaysAfterInitiation>7</DaysAfterInitiation></AbortIncompleteMultipartUpload>"
	endMarker = "<Expiration><ExpiredObjectDeleteMarker>true</ExpiredObjectDeleteMarker></Expiration>"
	endOlder  = "<NoncurrentVersionExpiration><NoncurrentDays>400</NoncurrentDays><NewerNoncurrentVersions>3</NewerNoncurrentVersions></NoncurrentVersionExpiration>"
)

func TestLifecycleConfiguration(t *testing.T) {
	c := newBucket(t)
	put := func(document string, headers ...string) *answer {
		return c.do("PUT", "/bucket?lifecycle", document, headers...)
	}
	get := func() *answer { return c.do("GET", "/bucket?lifecycle", "") }
	get().expect(404, "NoSuchLifecycleConfiguration")
	c.do("GET", "/missing?lifecycle", "").expect(404, "NoSuchBucket")
	c.do("PUT", "/missing?lifecycle", lifecycleDocument("")).expect(404, "NoSuchBucket")

	every := lifecycleDocument(
		ruleOf("everything", "<And>"+logs+coldTag+"<ObjectSizeGreaterThan>0</ObjectSizeGreaterThan><ObjectSizeLessThan>1099511627776001</ObjectSizeLessThan></And>",
			moveAfter(120, "GLACIER")+moveAfter(30, "STANDARD_IA")+expireAfter(121)+moveNoncurrent(0, "GLACIER")+endOlder),
		ruleOf("dates", coldTag, moveOn("2030-01-01T00:00:00.000Z", "ONEZONE_IA")+moveOn("2030-01-02T00:00:00.000Z", "DEEP_ARCHIVE")+expireOn("2030-01-03T00:00:00.000Z")),
		ruleOf("markers", "", endMarker+endUpload),
		"<ID>old</ID><Prefix></Prefix><Status>Disabled</Status>"+expireAfter(1),
	)
	put(every).expect(200, "").expectBody("").expectHeaders(minimumSize, defaultMinimumObject)
	get().expect(200, "").expectBody(xmlHeader+every).expectHeaders(minimumSize, defaultMinimumObject)

	// S3 returns its own order of the elements, the time of a day, and a name for a rule that has none.
	put(lifecycleDocument("<Status>Enabled</Status>"+expireOn("2030-01-01")+"<Filter>"+logs+"</Filter><ID></ID>"), minimumSize, "VARIES_by_storage_class").
		expect(200, "").expectHeaders(minimumSize, "varies_by_storage_class")
	named := get().expect(200, "").expectHeaders(minimumSize, "varies_by_storage_class")
	if named.element("ID") == "" {
		t.Errorf("no name in %s", named.body)
	}
	kept := named.expectBody(xmlHeader + lifecycleDocument(ruleOf(named.element("ID"), logs, expireOn("2030-01-01T00:00:00.000Z")))).body

	put(lifecycleDocument(ruleOf("a", logs, expireAfter(0)))).expect(400, "InvalidArgument")
	get().expect(200, "").expectBody(kept)
	c.do("DELETE", "/bucket?lifecycle", "").expect(204, "")
	c.do("DELETE", "/bucket?lifecycle", "").expect(204, "")
	get().expect(404, "NoSuchLifecycleConfiguration")
}

func TestLifecycleRefusals(t *testing.T) {
	c := newBucket(t)
	refuse := func(code, message, document string, headers ...string) {
		t.Helper()
		refused := c.do("PUT", "/bucket?lifecycle", document, headers...).expect(400, code)
		if !strings.Contains(refused.element("Message"), message) {
			t.Errorf("%s\ngot %s\nexpected %s", document, refused.element("Message"), message)
		}
	}
	refuse("MissingRequestBodyError", "", "")
	refuse("MalformedXML", "", "<LifecycleConfiguration/>")
	many := make([]string, maxLifecycleRules+1)
	for i := range many {
		many[i] = ruleOf(fmt.Sprint(i), logs, expireAfter(1))
	}
	refuse("MalformedXML", "", lifecycleDocument(many...))
	c.do("PUT", "/bucket?lifecycle", lifecycleDocument(many[1:]...)).expect(200, "")
	for _, rule := range []string{
		"<ID>a</ID><Status>Enabled</Status>" + expireAfter(1),
		"<ID>a</ID>" + logs + "<Filter>" + logs + "</Filter><Status>Enabled</Status>" + expireAfter(1),
		"<ID>a</ID><Filter/>" + expireAfter(1),
		"<ID>a</ID><Filter/><Status>enabled</Status>" + expireAfter(1),
		ruleOf("a", logs+coldTag, expireAfter(1)),
		ruleOf("a", logs+"<And>"+logs+coldTag+"</And>", expireAfter(1)),
		ruleOf("a", "<And>"+logs+"</And>", expireAfter(1)),
		ruleOf("a", "<Tag><Key>tier</Key></Tag>", expireAfter(1)),
		ruleOf("a", "<Tag><Kee>tier</Kee><Value>cold</Value></Tag>", expireAfter(1)),
		ruleOf("a", "<Tags>"+coldTag+"</Tags>", expireAfter(1)),
		ruleOf("a", logs, "<Expiration/>"),
		ruleOf("a", logs, expireAfter(1)+expireAfter(2)),
		ruleOf("a", logs, expireOn("20300101")),
		ruleOf("a", logs, "<Expiration><Days>1</Days><ExpiredObjectDeleteMarker>true</ExpiredObjectDeleteMarker></Expiration>"),
		ruleOf("a", logs, moveAfter(1, "STANDARD")),
		ruleOf("a", logs, "<Transition><Days>1</Days></Transition>"),
		ruleOf("a", logs, "<Transition><StorageClass>GLACIER</StorageClass></Transition>"),
		ruleOf("a", logs, "<NoncurrentVersionExpiration/>"),
		ruleOf("a", logs, "<AbortIncompleteMultipartUpload/>"),
	} {
		refuse("MalformedXML", "", lifecycleDocument(rule))
	}

	long := strings.Repeat("a", maxRuleID+1)
	refuse("InvalidArgument", "ID length should not exceed allowed limit of 255", lifecycleDocument(ruleOf(long, logs, expireAfter(1))))
	refuse("InvalidArgument", "Rule ID must be unique.", lifecycleDocument(ruleOf("a", logs, expireAfter(1)), ruleOf("a", coldTag, expireAfter(1))))
	refuse("InvalidRequest", "Invalid TransitionDefaultMinimumObjectSize found: none", lifecycleDocument(ruleOf("a", logs, expireAfter(1))), minimumSize, "none")
	refuse("InvalidRequest", "Invalid TransitionDefaultMinimumObjectSize found: ", lifecycleDocument(ruleOf("a", logs, expireAfter(1))), minimumSize, "")
	const newYear = "2030-01-01T00:00:00Z"
	for _, one := range []struct{ code, message, filter, actions string }{
		{"InvalidRequest", "At least one action needs to be specified in a rule", logs, ""},
		{"InvalidRequest", "A Tag's Key must be a length between 1 and 128.", "<Tag><Key></Key><Value>a</Value></Tag>", expireAfter(1)},
		{"InvalidRequest", "Duplicate Tag Keys are not allowed.", "<And>" + coldTag + coldTag + "</And>", expireAfter(1)},
		{"InvalidRequest", "'ObjectSizeGreaterThan' should be between 0 and 1099511627776000.", "<ObjectSizeGreaterThan>1099511627776001</ObjectSizeGreaterThan>", expireAfter(1)},
		{"InvalidRequest", "'ObjectSizeLessThan' should be between 1 and 1099511627776000.", "<ObjectSizeLessThan>0</ObjectSizeLessThan>", expireAfter(1)},
		{"InvalidRequest", "'ObjectSizeLessThan' has to be a value greater than 'ObjectSizeGreaterThan'.",
			"<And><ObjectSizeGreaterThan>5</ObjectSizeGreaterThan><ObjectSizeLessThan>5</ObjectSizeLessThan></And>", expireAfter(1)},
		{"InvalidRequest", "AbortIncompleteMultipartUpload cannot be specified with Tags.", coldTag, endUpload},
		{"InvalidRequest", "ExpiredObjectDeleteMarker cannot be specified with Tags.", coldTag, endMarker},
		{"InvalidRequest", "ExpiredObjectDeleteMarker cannot be specified with Object Size.", "<ObjectSizeLessThan>5</ObjectSizeLessThan>", endMarker},

		{"InvalidArgument", "'Date' must be at midnight GMT", logs, expireOn("2030-01-01T08:00:00Z")},
		{"InvalidArgument", "'Days' for Expiration action must be a positive integer", logs, expireAfter(0)},
		{"InvalidArgument", "'Days' in Transition action must be nonnegative", logs, moveAfter(-1, "GLACIER")},
		{"InvalidArgument", "'NoncurrentDays' for NoncurrentVersionExpiration action must be a positive integer", logs, strings.Replace(endOlder, "400", "0", 1)},
		{"InvalidArgument", "'NewerNoncurrentVersions' for NoncurrentVersionExpiration action must be a positive integer and not exceed 100", logs, strings.Replace(endOlder, ">3<", ">101<", 1)},
		{"InvalidArgument", "'DaysAfterInitiation' for AbortIncompleteMultipartUpload action must be a positive integer", logs, strings.Replace(endUpload, "7", "0", 1)},

		{"InvalidRequest", "Found mixed 'Date' and 'Days' based Transition actions in lifecycle rule for filter '(prefix=logs/ and tag: key=tier, value=cold)'",
			"<And>" + logs + coldTag + "</And>", moveAfter(30, "STANDARD_IA") + moveOn(newYear, "GLACIER") + endUpload},
		{"InvalidRequest", "Found mixed 'Date' and 'Days' based Expiration and Transition actions in lifecycle rule for filter '()'", "", moveAfter(30, "STANDARD_IA") + expireOn(newYear)},
		{"InvalidRequest", "'StorageClass' must be different for 'Transition' actions in same 'Rule' with filter '(prefix=logs/)'", logs, moveAfter(1, "GLACIER") + moveAfter(2, "GLACIER")},
		{"InvalidArgument", "'Days' in the 'Transition' action for StorageClass 'GLACIER' for filter '(prefix=logs/)' must be greater than 'Days' in the 'Transition' action for StorageClass 'STANDARD_IA' for filter '(prefix=logs/)'",
			logs, moveAfter(40, "GLACIER") + moveAfter(50, "STANDARD_IA")},
		{"InvalidArgument", "'Date' in the 'Transition' action for StorageClass 'GLACIER' for filter '(objectsizegreaterthan=5)' must be greater than 'Date' in the 'Transition' action for StorageClass 'STANDARD_IA'",
			"<ObjectSizeGreaterThan>5</ObjectSizeGreaterThan>", moveOn(newYear, "STANDARD_IA") + moveOn(newYear, "GLACIER")},
		{"InvalidArgument", "'NoncurrentDays' in the 'NoncurrentVersionTransition' action for StorageClass 'DEEP_ARCHIVE' for filter '(prefix=logs/)' must be 90 days more than 'filter '(prefix=logs/)'' in the 'NoncurrentVersionTransition' action for StorageClass 'GLACIER'",
			logs, moveNoncurrent(10, "GLACIER") + moveNoncurrent(99, "DEEP_ARCHIVE")},
		{"InvalidArgument", "'Days' in the Expiration action for filter '(tag: key=tier, value=cold)' must be greater than 'Days' in the Transition action", coldTag, moveAfter(90, "GLACIER") + expireAfter(90)},
		{"InvalidArgument", "'Date' in the Expiration action for filter '(prefix=logs/)' must be later than 'Date' in the Transition action", logs, moveOn(newYear, "GLACIER") + expireOn(newYear)},
		{"InvalidArgument", "'NoncurrentDays' in the NoncurrentVersionExpiration action for filter '(prefix=logs/)' must be greater than", logs, moveNoncurrent(400, "GLACIER") + endOlder},
	} {
		refuse(one.code, one.message, lifecycleDocument(ruleOf("a", one.filter, one.actions)))
	}
	refuse("InvalidRequest", "lifecycle rule for prefix 'logs/'", lifecycleDocument("<ID>a</ID>"+logs+"<Status>Enabled</Status>"+moveOn(newYear, "GLACIER")+expireAfter(1)))
}
