package s3

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// pages walks a listing to its end, and returns the keys and the groups in the order they came.
func (c *client) pages(query string, next func(*answer) string) []string {
	c.t.Helper()
	var found []string
	follow := ""
	for range 100 {
		page := c.do("GET", "/bucket?"+query+follow, "").expect(200, "")
		found = append(found, page.elements("Key")...)
		for _, part := range strings.Split(page.body, "<CommonPrefixes><Prefix>")[1:] {
			group, _, _ := strings.Cut(part, "<")
			found = append(found, group)
		}
		if page.element("IsTruncated") == "false" {
			return found
		}
		follow = next(page)
	}
	c.t.Fatalf("the listing %s does not end", query)
	return nil
}

func TestListings(t *testing.T) {
	c := newBucket(t)
	keys := []string{"a", "a/b", "a/b/c", "a/c", "b+c", "b c", "é", "folder/1", "folder/2", "folder/sub/1", "folder/sub/2", "z"}
	for _, key := range keys {
		c.do("PUT", "/bucket/"+url.PathEscape(key), key).expect(200, "")
	}
	first := func(page *answer) string {
		return "&marker=" + url.QueryEscape(page.elements("Key")[len(page.elements("Key"))-1])
	}
	marker := func(page *answer) string { return "&marker=" + url.QueryEscape(page.element("NextMarker")) }
	token := func(page *answer) string {
		return "&continuation-token=" + url.QueryEscape(page.element("NextContinuationToken"))
	}
	for query, expected := range map[string][]string{
		"":                                {"a", "a/b", "a/b/c", "a/c", "b c", "b+c", "folder/1", "folder/2", "folder/sub/1", "folder/sub/2", "z", "é"},
		"prefix=folder%2F":                {"folder/1", "folder/2", "folder/sub/1", "folder/sub/2"},
		"prefix=none":                     nil,
		"delimiter=%2F":                   {"a", "a/", "b c", "b+c", "folder/", "z", "é"},
		"delimiter=%2F&prefix=folder%2F":  {"folder/1", "folder/2", "folder/sub/"},
		"delimiter=%2F&prefix=folder":     {"folder/"},
		"delimiter=sub&prefix=folder%2Fs": {"folder/sub/1", "folder/sub/2"},
	} {
		slices.Sort(expected)
		for limit := range len(keys) + 1 {
			paged := query + "&max-keys=" + fmt.Sprint(limit+1)
			older := first
			if strings.Contains(query, "delimiter") {
				older = marker
			}
			for version, found := range [][]string{c.pages(paged, older), c.pages("list-type=2&"+paged, token)} {
				// A page shows its groups behind its keys. With one line on each, all are in order.
				if limit > 0 {
					slices.Sort(found)
				}
				if !slices.Equal(found, expected) {
					t.Errorf("version %d of %q in pages of %d gave %q, expected %q", version+1, query, limit+1, found, expected)
				}
			}
		}
	}

	page := c.do("GET", "/bucket?list-type=2&encoding-type=url&prefix=b&start-after=b%20&fetch-owner=true&delimiter=%26", "").expect(200, "")
	for name, value := range map[string]string{"Key": "b%20c,b%2Bc", "StartAfter": "b%20", "KeyCount": "2", "MaxKeys": "1000", "EncodingType": "url",
		"IsTruncated": "false", "ID": owner + "," + owner, "Delimiter": "%26", "StorageClass": "STANDARD,STANDARD", "Size": "3,3"} {
		if found := page.element(name); found != value {
			t.Errorf("%s is %q, expected %q", name, found, value)
		}
	}
	// A page behind a key inside a group does not show the group again.
	if found := c.do("GET", "/bucket?delimiter=%2F&marker=folder%2F1", "").element("Prefix"); found != "" {
		t.Errorf("the group %s appears behind one of its keys", found)
	}
	for _, empty := range []string{"/bucket?max-keys=0", "/bucket?list-type=2&max-keys=0", "/bucket?marker=%F0%9F%98%80"} {
		if page := c.do("GET", empty, "").expect(200, ""); page.element("Key") != "" || page.element("IsTruncated") != "false" {
			t.Errorf("%s gave %s", empty, page.body)
		}
	}
	for _, wrong := range []string{"max-keys=x", "max-keys=-1", "encoding-type=", "encoding-type=html", "list-type=2&continuation-token=x", "list-type=2&continuation-token="} {
		c.do("GET", "/bucket?"+wrong, "").expect(400, "InvalidArgument")
	}
	c.do("GET", "/missing", "").expect(404, "NoSuchBucket")
}
