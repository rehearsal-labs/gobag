package s3

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// freeFields need no condition in the policy, nor do those that start with x-ignore-.
var freeFields = []string{"policy", "signature", "awsaccesskeyid", "x-amz-signature"}

// sizeRange holds the sizes that the file of a form may have.
type sizeRange struct{ least, most int64 }

func (s sizeRange) check(size int64) error {
	proposed := strconv.FormatInt(size, 10)
	switch {
	case size < s.least:
		return badRequest("EntityTooSmall", "Your proposed upload is smaller than the minimum allowed size",
			"ProposedSize", proposed, "MinSizeAllowed", strconv.FormatInt(s.least, 10))
	case size > s.most:
		return badRequest("EntityTooLarge", "Your proposed upload exceeds the maximum allowed size",
			"ProposedSize", proposed, "MaxSizeAllowed", strconv.FormatInt(s.most, 10))
	}
	return nil
}

func invalidPolicy(why string) error {
	return badRequest("InvalidPolicyDocument", "Invalid Policy: "+why)
}

func againstPolicy(why string) error {
	return fail(http.StatusForbidden, "AccessDenied", "Invalid according to Policy: "+why)
}

// checkPolicy compares the fields with the policy of the form: all of its conditions must hold, and
// each field needs one.
func (f *form) checkPolicy(now time.Time) (sizeRange, error) {
	sizes := sizeRange{0, maxUpload}
	decoded, err := base64.StdEncoding.DecodeString(f.field("policy"))
	if err != nil {
		return sizes, invalidPolicy("Invalid Base64.")
	}
	// A struct would take the names in any case, which S3 does not.
	var policy map[string]json.RawMessage
	if err := json.Unmarshal(decoded, &policy); err != nil {
		return sizes, invalidPolicy("Invalid JSON.")
	}
	var expiration string
	if err := json.Unmarshal(policy["expiration"], &expiration); err != nil {
		return sizes, invalidPolicy("Policy missing expiration.")
	}
	var conditions []json.RawMessage
	if err := json.Unmarshal(policy["conditions"], &conditions); err != nil {
		return sizes, invalidPolicy("Policy missing conditions.")
	}
	expires, err := time.Parse(time.RFC3339, expiration)
	if err != nil {
		return sizes, invalidPolicy("Invalid 'expiration' value: '" + expiration + "'")
	}
	if !now.Before(expires) {
		return sizes, againstPolicy("Policy expired.")
	}

	covered := slices.Clone(freeFields)
	for _, one := range conditions {
		field, err := f.checkCondition(one, &sizes)
		if err != nil {
			return sizes, err
		}
		covered = append(covered, strings.ToLower(field))
	}
	for _, one := range f.fields {
		if name := strings.ToLower(one.name); !strings.HasPrefix(name, "x-ignore-") && !slices.Contains(covered, name) {
			return sizes, againstPolicy("Extra input fields: " + one.name)
		}
	}
	return sizes, nil
}

// checkCondition checks one condition and returns the field it is about. A condition on the size
// narrows the range, because the file is still to come.
func (f *form) checkCondition(condition json.RawMessage, sizes *sizeRange) (string, error) {
	var parts []json.RawMessage
	var simple map[string]json.RawMessage
	if err := json.Unmarshal(condition, &simple); err == nil {
		if len(simple) != 1 {
			return "", invalidPolicy("Invalid Simple-Condition: Simple-Conditions must have exactly one property specified.")
		}
		for name, value := range simple {
			parts = []json.RawMessage{json.RawMessage(`"eq"`), json.RawMessage(strconv.Quote("$" + name)), value}
		}
	} else if err := json.Unmarshal(condition, &parts); err != nil || len(parts) != 3 {
		return "", invalidPolicy("Invalid Condition: a condition must have three parts.")
	}
	failed := againstPolicy("Policy Condition failed: [" + string(parts[0]) + ", " + string(parts[1]) + ", " + string(parts[2]) + "]")

	var kind, field, wanted string
	if err := json.Unmarshal(parts[0], &kind); err != nil {
		return "", invalidPolicy("Invalid Condition: its first part must be a string.")
	}
	kind = strings.ToLower(kind)
	if kind == "content-length-range" {
		least, leastError := strconv.ParseInt(strings.Trim(string(parts[1]), `"`), 10, 64)
		most, mostError := strconv.ParseInt(strings.Trim(string(parts[2]), `"`), 10, 64)
		switch {
		case leastError != nil || mostError != nil:
			return "", failed
		case least < 0 || most < 0:
			return "", invalidPolicy("Invalid content-length-range: a size must not be negative.")
		}
		sizes.least, sizes.most = max(sizes.least, least), min(sizes.most, most)
		return "", nil
	}
	if json.Unmarshal(parts[1], &field) != nil || json.Unmarshal(parts[2], &wanted) != nil {
		return "", invalidPolicy("Invalid Simple-Condition: value must be a string.")
	}
	name, isField := strings.CutPrefix(field, "$")
	value := f.field(name)
	holds := kind == "eq" && value == wanted || kind == "starts-with" && strings.HasPrefix(value, wanted)
	if !isField || !f.has(name) || !holds {
		return "", failed
	}
	return name, nil
}
