// Package child is the child-process side of a Go client: one JSON line in, one JSON line out.
package child

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
)

// Values holds what an operation of the story may name.
type Values struct {
	Op                 string
	Bucket             string
	Key                string
	File               string
	Folder             string
	Prefix             string
	Delimiter          string
	Method             string
	Expires            int
	Part               int32
	Keys               []string
	Tags               map[string]string
	Replace            *Values
	Metadata           map[string]string
	Parts              []Part
	PageSize           int32   `json:"page_size"`
	SourceKey          string  `json:"source_key"`
	UploadID           string  `json:"upload_id"`
	VersionID          *string `json:"version_id"`
	ContentType        *string `json:"content_type"`
	CacheControl       *string `json:"cache_control"`
	ContentDisposition *string `json:"content_disposition"`
	ContentLanguage    *string `json:"content_language"`
	IfMatch            *string `json:"if_match"`
	IfNoneMatch        *string `json:"if_none_match"`
	Range              *string
	ChecksumSHA256     *string `json:"checksum_sha256"`
}

type Part struct {
	Part int32  `json:"part"`
	ETag string `json:"etag"`
	Size int64  `json:"size"`
}

// Fields is one answer.
type Fields map[string]any

// Refusal is an S3 error as the client reports it.
type Refusal struct {
	Code    string `json:"code"`
	Status  int    `json:"status"`
	Message string `json:"message"`
}

// Serve answers until its input ends. refusal turns the client's error into code and status, where it has them.
func Serve(operations map[string]func(Values) (Fields, error), refusal func(error) Refusal) {
	input := bufio.NewReader(os.Stdin)
	output := json.NewEncoder(os.Stdout)
	for {
		line, err := input.ReadBytes('\n')
		if err != nil {
			return
		}
		var values Values
		if err := json.Unmarshal(line, &values); err != nil {
			panic(err)
		}
		operation, known := operations[values.Op]
		if !known {
			output.Encode(Fields{"error": Refusal{Message: "the adapter has no operation " + values.Op}})
			continue
		}
		got, err := operation(values)
		if err != nil {
			told := refusal(err)
			told.Message = err.Error()
			output.Encode(Fields{"error": told})
			continue
		}
		if got == nil {
			got = Fields{}
		}
		output.Encode(Fields{"ok": got})
	}
}

// PutFolder calls put for every file of the folder, eight at a time.
func PutFolder(v Values, put func(Values) (Fields, error)) (Fields, error) {
	work, results := make(chan string), make(chan error)
	for range 8 {
		go func() {
			var first error
			for file := range work {
				if _, err := put(Values{Bucket: v.Bucket, Key: v.Prefix + filepath.Base(file), File: file}); err != nil {
					first = err
				}
			}
			results <- first
		}()
	}
	for _, file := range Must(filepath.Glob(v.Folder + "/*")) {
		work <- file
	}
	close(work)
	var all error
	for range 8 {
		all = errors.Join(all, <-results)
	}
	return nil, all
}

// Must is for what cannot fail in a working set-up, such as reading a file the runner made.
func Must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

// Unseekable hides everything but Read, so that a client learns neither length nor position.
type Unseekable struct{ io.Reader }

// Version names a dependency and the version that was built in.
func Version(path string) (Fields, error) {
	build, _ := debug.ReadBuildInfo()
	for _, module := range build.Deps {
		if module.Path == path {
			return Fields{"version": path + " " + module.Version}, nil
		}
	}
	return Fields{"version": path}, nil
}
