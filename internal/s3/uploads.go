package s3

import (
	"net/http"
	"slices"
	"time"
)

// upload is a multipart upload. The mutex of its bucket guards it. One that has ended stays with its
// bucket, because S3 still knows its ID.
type upload struct {
	id     string
	draft  object  // what the start of the upload said about the finished object
	before *object // the version that was current at the start, or nil
	parts  uploadedParts
	ended  bool
}

// uploadedPart is a part of an upload that has not ended. Nobody changes it once it is kept.
type uploadedPart struct {
	part
	modified time.Time
	content  content
}

// uploadedParts holds the parts by their numbers.
type uploadedParts map[int]*uploadedPart

func (p uploadedParts) release() {
	for _, one := range p {
		one.content.release()
	}
}

// sorted returns the parts in the order of their numbers.
func (p uploadedParts) sorted() []part {
	all := make([]part, 0, len(p))
	for _, one := range p {
		all = append(all, one.part)
	}
	slices.SortFunc(all, func(a, b part) int { return a.Number - b.Number })
	return all
}

func noSuchUpload(id string) error {
	return fail(http.StatusNotFound, "NoSuchUpload",
		"The specified upload does not exist. The upload ID may be invalid, or the upload may have been aborted or completed.", "UploadId", id)
}

// start adds an upload.
func (b *bucket) start(added *upload) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if b.deleted {
		return noSuchBucket(b.name)
	}
	b.date(&added.draft)
	added.before = current(b.versions[added.draft.Key])
	b.uploads[added.draft.Key] = append(b.uploads[added.draft.Key], added)
	return nil
}

// issued returns the upload with an ID, which may have ended. The caller holds the mutex.
func (b *bucket) issued(key, id string) *upload {
	at := slices.IndexFunc(b.uploads[key], func(one *upload) bool { return one.id == id })
	if at < 0 {
		return nil
	}
	return b.uploads[key][at]
}

// upload returns an upload that has not ended.
func (b *bucket) upload(key, id string) (*upload, error) {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	if found := b.issued(key, id); found != nil && !found.ended {
		return found, nil
	}
	return nil, noSuchUpload(id)
}

// keep adds a part to an upload, in place of an earlier one with its number. It takes over the
// caller's hold on the content when it succeeds.
func (b *bucket) keep(to *upload, added *uploadedPart) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if to.ended {
		return noSuchUpload(to.id)
	}
	if old := to.parts[added.Number]; old != nil {
		old.content.release()
	}
	to.parts[added.Number] = added
	return nil
}

// openParts returns the parts that an upload has now. The caller must release them.
func (b *bucket) openParts(of *upload) uploadedParts {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	all := make(uploadedParts, len(of.parts))
	for number, one := range of.parts {
		one.content.hold()
		all[number] = one
	}
	return all
}

// abort ends an upload. One that has ended before is no error.
func (b *bucket) abort(key, id string) (*upload, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	found := b.issued(key, id)
	if found == nil {
		return nil, noSuchUpload(id)
	}
	found.end()
	return found, nil
}

// end lets go of the parts. The caller holds the mutex of the bucket.
func (u *upload) end() {
	u.parts.release()
	u.parts, u.before, u.ended = nil, nil, true
}

// endUploads is for a bucket that is deleted. The caller holds its mutex.
func (b *bucket) endUploads() {
	for _, ofKey := range b.uploads {
		for _, one := range ofKey {
			one.end()
		}
	}
}

// isOvertaken reports whether somebody wrote or deleted the key since the upload started. A change
// of the ACL or of the tags is neither.
func (u *upload) isOvertaken(current *object) bool {
	if current == nil || u.before == nil {
		return current != u.before
	}
	return !current.Modified.Equal(u.before.Modified) || !slices.Equal(current.Content, u.before.Content)
}
