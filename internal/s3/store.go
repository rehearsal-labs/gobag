package s3

import (
	"cmp"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// nullVersion is the version of every object in a bucket without versioning.
const nullVersion = "null"

// object is one version of a key. A published one is never changed: whoever wants to change it
// publishes a changed copy.
type object struct {
	Key          string
	Version      string
	DeleteMarker bool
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

// lock is what protects a version against deletion.
type lock struct {
	Mode        string // GOVERNANCE, COMPLIANCE or empty
	RetainUntil time.Time
	LegalHold   bool
}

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

	mutex    sync.RWMutex
	acl      []grant
	cors     []corsRule
	deleted  bool                 // A request that found the bucket earlier may still hold it.
	keys     []string             // sorted by their bytes
	versions map[string][]*object // the newest first, and never empty
	uploads  map[string][]*upload // of each key, in the order in which they started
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
	if !isBucketName(name) {
		return nil, invalidBucketName(name)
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
		return fail(http.StatusConflict, "BucketNotEmpty", "The bucket you tried to delete is not empty", "BucketName", name)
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

// find returns the current version of a key, or the one asked for.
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
	versions := b.versions[key]
	if version == "" && len(versions) > 0 && !versions[0].DeleteMarker {
		return versions[0], nil
	}
	if version == "" {
		return nil, noSuchKey(key)
	}
	at := slices.IndexFunc(versions, func(one *object) bool { return one.Version == version })
	if at < 0 {
		if version == nullVersion {
			return nil, noSuchVersion(key, version)
		}
		return nil, invalidArgument("Invalid version id specified", "versionId", version)
	}
	return versions[at], nil
}

func noSuchVersion(key, version string) error {
	return fail(http.StatusNotFound, "NoSuchVersion", "The specified version does not exist.", "Key", key, "VersionId", version)
}

// condition decides on a write from the current version of the key, which may be nil.
type condition func(current *object) error

// publish makes an object the current version of its key, if the condition holds at that moment. It
// takes over the caller's hold on the content when it succeeds.
func (b *bucket) publish(written *object, allowed condition) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if b.deleted {
		return noSuchBucket(b.name)
	}
	versions := b.versions[written.Key]
	if err := allowed(current(versions)); err != nil {
		return err
	}
	written.Version = nullVersion
	if written.Modified.IsZero() {
		written.Modified = time.Now().UTC().Truncate(time.Second)
	}
	if versions == nil {
		at, _ := slices.BinarySearch(b.keys, written.Key)
		b.keys = slices.Insert(b.keys, at, written.Key)
	}
	b.versions[written.Key] = []*object{written}
	for _, old := range versions {
		old.Content.release()
	}
	return nil
}

// change replaces a version by a copy that differs in something other than its content.
func (b *bucket) change(key, version string, edit func(*object)) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	found, err := b.findLocked(key, version)
	if err != nil {
		return err
	}
	changed := *found
	edit(&changed)
	versions := slices.Clone(b.versions[key])
	versions[slices.Index(versions, found)] = &changed
	b.versions[key] = versions
	return nil
}

// remove deletes a key, if the condition holds at that moment. A missing key is no error.
func (b *bucket) remove(key, version string, allowed condition) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	versions := b.versions[key]
	if version != "" && version != nullVersion {
		return invalidArgument("Invalid version id specified", "versionId", version)
	}
	if len(versions) == 0 {
		return nil
	}
	if err := allowed(current(versions)); err != nil {
		return err
	}
	delete(b.versions, key)
	at, _ := slices.BinarySearch(b.keys, key)
	b.keys = slices.Delete(b.keys, at, at+1)
	for _, old := range versions {
		old.Content.release()
	}
	return nil
}

func current(versions []*object) *object {
	if len(versions) == 0 || versions[0].DeleteMarker {
		return nil
	}
	return versions[0]
}
