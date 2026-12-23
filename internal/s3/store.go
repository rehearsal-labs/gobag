package s3

import (
	"cmp"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// nullVersion is the version of every object that was written while its bucket kept no versions.
const nullVersion = "null"

// object is one version of a key. A published one is never changed: whoever wants to change it
// publishes a changed copy.
type object struct {
	Key          string
	Version      string
	Order        int64     // of all writes to the bucket
	DeleteMarker bool      // It stands for the deletion of the key, and has no content.
	Modified     time.Time // in whole seconds, as the headers show it
	Size         int64
	ETag         string // without the quotes
	Checksum     checksum
	Parts        []part // of a multipart upload, else nil
	StorageClass string
	Headers      map[string]string // the headers of S3's own metadata, such as content-type
	Metadata     map[string]string // without the prefix x-amz-meta-
	Tags         []tag
	Lock         lock
	ACL          []grant
	Content      content
}

// part is one part of a multipart upload. Its bytes are a stretch of the object's content.
type part struct {
	Number   int
	Size     int64
	ETag     string
	Checksum checksum
}

type tag struct{ Key, Value string }

type store struct {
	pieces  pieces
	mutex   sync.RWMutex
	buckets map[string]*bucket
}

type bucket struct {
	name       string
	region     string
	constraint string // the location the creator asked for, which may be another name of the region
	created    time.Time

	mutex      sync.RWMutex
	acl        []grant
	cors       []corsRule
	tags       []tag
	encryption *encryptionRule // nil until somebody sets one
	lifecycle  *lifecycle
	versioning versioning
	locks      *lockConfiguration   // is nil in a bucket without object lock
	deleted    bool                 // A request that found the bucket earlier may still hold it.
	order      int64                // of the last write
	keys       []string             // sorted by their bytes
	versions   map[string][]*object // the newest first, and never empty
	uploads    map[string][]*upload // of each key, in the order in which they started
}

func newStore(folder string) *store {
	return &store{pieces: pieces{folder: filepath.Join(folder, "s3")}, buckets: map[string]*bucket{}}
}

func (s *store) bucket(name string) (*bucket, error) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	if found := s.buckets[name]; found != nil {
		return found, nil
	}
	if len(name) < minBucketName {
		return nil, invalidBucketName(name) // Any other name that breaks the rules is only missing.
	}
	return nil, noSuchBucket(name)
}

// create adds a bucket, or returns the one that has the name already.
func (s *store) create(added *bucket) (existing *bucket) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if existing := s.buckets[added.name]; existing != nil {
		return existing
	}
	added.versions, added.uploads = map[string][]*object{}, map[string][]*upload{}
	s.buckets[added.name] = added
	return nil
}

func (s *store) delete(name string) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	found := s.buckets[name]
	if found == nil {
		return noSuchBucket(name)
	}
	found.mutex.Lock()
	defer found.mutex.Unlock()
	if len(found.keys) > 0 {
		message := "The bucket you tried to delete is not empty"
		if found.versioning.Status != "" {
			message += ". You must delete all versions in the bucket."
		}
		return fail(http.StatusConflict, "BucketNotEmpty", message, "BucketName", name)
	}
	found.deleted = true
	found.endUploads()
	delete(s.buckets, name)
	return nil
}

// list returns the buckets sorted by name.
func (s *store) list() []*bucket {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	all := make([]*bucket, 0, len(s.buckets))
	for _, one := range s.buckets {
		all = append(all, one)
	}
	slices.SortFunc(all, func(a, b *bucket) int { return cmp.Compare(a.name, b.name) })
	return all
}

func readSetting[T any](of *bucket, setting *T) T {
	of.mutex.RLock()
	defer of.mutex.RUnlock()
	return *setting
}

func writeSetting[T any](of *bucket, setting *T, value T) {
	of.mutex.Lock()
	defer of.mutex.Unlock()
	*setting = value
}

// find returns the current version of a key, or the one asked for. In place of a delete marker it
// returns a hidden error.
func (b *bucket) find(key, version string) (*object, error) {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	return b.findLocked(key, version)
}

// open is find for a caller who reads the content, and must release it.
func (b *bucket) open(key, version string) (*object, error) {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	found, err := b.findLocked(key, version)
	if err == nil {
		found.Content.hold()
	}
	return found, err
}

func (b *bucket) findLocked(key, version string) (*object, error) {
	versions, at := b.versions[key], 0
	if version != "" {
		at = indexVersion(versions, version)
	}
	switch {
	case version == "" && len(versions) == 0:
		return nil, noSuchKey(key)
	case at < 0:
		return nil, noSuchVersion(key, version)
	case versions[at].DeleteMarker:
		return nil, &hidden{versions[at]}
	}
	return versions[at], nil
}

func indexVersion(versions []*object, version string) int {
	return slices.IndexFunc(versions, func(one *object) bool { return one.Version == version })
}

// hidden is what a request finds where a delete marker is. It tells the client that there is no such
// key, unless the operation has another answer.
type hidden struct{ marker *object }

func (h *hidden) Error() string { return "the version is a delete marker" }
func (h *hidden) Unwrap() error { return noSuchKey(h.marker.Key) }

func noSuchVersion(key, version string) error {
	return fail(http.StatusNotFound, "NoSuchVersion", "The specified version does not exist.", "Key", key, "VersionId", version)
}

// condition decides on a write from the version that it is about, which is the current one of the key
// unless the request names another. There may be none.
type condition func(found *object) error

// publish makes an object the current version of its key, if the condition holds at that moment. It
// takes over the caller's hold on the content when it succeeds.
func (b *bucket) publish(written *object, allowed condition) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if b.deleted {
		return noSuchBucket(b.name)
	}
	if err := allowed(current(b.versions[written.Key])); err != nil {
		return err
	}
	b.add(written)
	return nil
}

// add puts a version in its place among the others. Unless the bucket keeps versions, it replaces the
// null version.
func (b *bucket) add(written *object) {
	b.date(written)
	others := b.versions[written.Key]
	if written.Version == nullVersion {
		_, others = without(others, nullVersion)
	}
	b.set(written.Key, slices.Insert(slices.Clone(others), behind(others, written.Order), written))
}

// date gives a version its place among all writes to the bucket, and its ID. An object that comes in
// parts has its place from the start of the upload, and so whatever is written until the upload is
// complete stays in front of it.
func (b *bucket) date(written *object) {
	if written.Order == 0 {
		now := time.Now()
		b.order = max(b.order+1, now.UnixNano())
		written.Order, written.Modified = b.order, now.UTC().Truncate(time.Second)
	}
	written.Version = nullVersion
	if b.versioning.Status == versioningEnabled {
		written.Version = newVersion(written.Order)
	}
}

// behind returns the place of the first version that is older than a place among all writes.
func behind(versions []*object, order int64) int {
	at := slices.IndexFunc(versions, func(one *object) bool { return one.Order < order })
	if at < 0 {
		return len(versions)
	}
	return at
}

// without takes a version out of the others and lets go of its content.
func without(versions []*object, version string) (removed *object, others []*object) {
	at := indexVersion(versions, version)
	if at < 0 {
		return nil, versions
	}
	versions[at].Content.release()
	return versions[at], slices.Delete(slices.Clone(versions), at, at+1)
}

// set replaces the versions of a key. A key without any disappears.
func (b *bucket) set(key string, versions []*object) {
	at, known := slices.BinarySearch(b.keys, key)
	switch {
	case len(versions) > 0 && !known:
		b.keys = slices.Insert(b.keys, at, key)
	case len(versions) == 0 && known:
		b.keys = slices.Delete(b.keys, at, at+1)
	}
	if len(versions) == 0 {
		delete(b.versions, key)
		return
	}
	b.versions[key] = versions
}

// change replaces a version by a copy that differs in something other than its content, if the
// condition holds at that moment.
func (b *bucket) change(key, version string, allowed condition, edit func(*object)) (*object, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	found, err := b.findLocked(key, version)
	if err != nil {
		return nil, err
	}
	if err := allowed(found); err != nil {
		return nil, err
	}
	changed := *found
	edit(&changed)
	versions := slices.Clone(b.versions[key])
	versions[slices.Index(versions, found)] = &changed
	b.versions[key] = versions
	return &changed, nil
}

// remove deletes one version for good, if the condition holds at that moment. Without a version it
// hides the key behind a delete marker, unless the bucket never had versioning. It returns the
// version that it removed or the marker that it added, and nil where there was nothing to remove.
func (b *bucket) remove(key, version string, allowed condition) (*object, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if b.deleted {
		return nil, noSuchBucket(b.name)
	}
	versions := b.versions[key]
	if err := allowed(about(versions, version)); err != nil {
		return nil, err
	}
	if version == "" && b.versioning.Status != "" {
		marker := &object{Key: key, DeleteMarker: true}
		b.add(marker)
		return marker, nil
	}
	if version == "" {
		version = nullVersion
	}
	removed, others := without(versions, version)
	b.set(key, others)
	return removed, nil
}

// about returns the version that a request names, or the current one, or nil.
func about(versions []*object, version string) *object {
	if version == "" {
		return current(versions)
	}
	if at := indexVersion(versions, version); at >= 0 {
		return versions[at]
	}
	return nil
}

func current(versions []*object) *object {
	if len(versions) == 0 || versions[0].DeleteMarker {
		return nil
	}
	return versions[0]
}
