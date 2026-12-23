package s3

import (
	"slices"
	"sort"
	"strings"
)

// maxPage is the most lines of a page, however many are asked for.
const maxPage = 1000

// listing asks for one page of names in the order of their bytes. Every listing goes through it.
type listing struct {
	prefix    string
	delimiter string
	after     string // The page starts behind this name, or behind the group that holds it.
	within    bool   // The page starts with what under still returns for the name in after.
	limit     int
}

// page is the answer to a listing. The items and the groups count together against the limit.
type page[T any] struct {
	items     []T
	groups    []string // the beginnings that the keys share up to the delimiter
	last      string   // the last key or group on the page
	truncated bool
}

// list collects a page from sorted keys. What is under a key is up to the caller, and a key with
// nothing under it does not appear, nor does a group of such keys.
func list[T any](keys []string, query listing, under func(key string) []T) page[T] {
	var result page[T]
	if query.limit == 0 {
		return result
	}
	full := func() bool { return len(result.items)+len(result.groups) == query.limit }
	position, _ := slices.BinarySearch(keys, max(query.prefix, query.after))
	for position < len(keys) && strings.HasPrefix(keys[position], query.prefix) {
		key := keys[position]
		if group := query.group(key); group != "" {
			start := position
			position += sort.Search(len(keys)-start, func(i int) bool { return !strings.HasPrefix(keys[start+i], group) })
			visible := func(key string) bool { return len(under(key)) > 0 }
			if strings.HasPrefix(query.after, group) || !slices.ContainsFunc(keys[start:position], visible) {
				continue
			}
			if full() {
				result.truncated = true
				return result
			}
			result.groups = append(result.groups, group)
			result.last = group
			continue
		}
		position++
		if key == query.after && !query.within {
			continue
		}
		for _, item := range under(key) {
			if full() {
				result.truncated = true
				return result
			}
			result.items = append(result.items, item)
			result.last = key
		}
	}
	return result
}

// group returns the key up to the first delimiter behind the prefix, or nothing.
func (l listing) group(key string) string {
	if l.delimiter == "" {
		return ""
	}
	at := strings.Index(key[len(l.prefix):], l.delimiter)
	if at < 0 {
		return ""
	}
	return key[:len(l.prefix)+at+len(l.delimiter)]
}
