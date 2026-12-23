// The story's operations with minio-go in its default configuration.
package main

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/tags"

	. "gobag.test/s3/clients/go/child"
)

var (
	always = context.Background()
	client = connect()
)

// minio-go takes a host and a port, not an address, and reads no endpoint from the environment.
func connect() minio.Core {
	address := Must(url.Parse(os.Getenv("AWS_ENDPOINT_URL_S3")))
	return *Must(minio.NewCore(address.Host, &minio.Options{Creds: credentials.NewEnvAWS(), Secure: address.Scheme == "https"}))
}

func text(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func headers(v Values) minio.PutObjectOptions {
	options := minio.PutObjectOptions{ContentType: text(v.ContentType), CacheControl: text(v.CacheControl),
		ContentDisposition: text(v.ContentDisposition), ContentLanguage: text(v.ContentLanguage), UserMetadata: v.Metadata}
	if v.IfNoneMatch != nil {
		options.SetMatchETagExcept(*v.IfNoneMatch)
	}
	if v.ChecksumSHA256 != nil {
		options.UserMetadata = map[string]string{"X-Amz-Checksum-Sha256": *v.ChecksumSHA256}
	}
	return options
}

func put(v Values) (Fields, error) {
	body := Must(os.ReadFile(v.File))
	got, err := client.Client.PutObject(always, v.Bucket, v.Key, bytes.NewReader(body), int64(len(body)), headers(v))
	return Fields{"etag": got.ETag, "version_id": got.VersionID}, err
}

func read(v Values) minio.GetObjectOptions {
	options := minio.GetObjectOptions{VersionID: text(v.VersionID)}
	for name, value := range map[string]*string{"Range": v.Range, "If-Match": v.IfMatch, "If-None-Match": v.IfNoneMatch} {
		if value != nil {
			options.Set(name, *value)
		}
	}
	return options
}

var operations = map[string]func(Values) (Fields, error){
	"version": func(Values) (Fields, error) { return Version("github.com/minio/minio-go/v7") },

	"create_bucket": func(v Values) (Fields, error) {
		return nil, client.MakeBucket(always, v.Bucket, minio.MakeBucketOptions{Region: os.Getenv("AWS_REGION")})
	},
	"head_bucket": func(v Values) (Fields, error) {
		found, err := client.BucketExists(always, v.Bucket)
		if err == nil && !found {
			err = minio.ErrorResponse{StatusCode: http.StatusNotFound}
		}
		return nil, err
	},
	"list_buckets": func(Values) (Fields, error) {
		got, err := client.ListBuckets(always)
		names := []string{}
		for _, bucket := range got {
			names = append(names, bucket.Name)
		}
		return Fields{"buckets": names}, err
	},
	"bucket_location": func(v Values) (Fields, error) {
		region, err := client.GetBucketLocation(always, v.Bucket)
		return Fields{"region": region}, err
	},
	"delete_bucket": func(v Values) (Fields, error) { return nil, client.RemoveBucket(always, v.Bucket) },

	"put": put,
	"put_file": func(v Values) (Fields, error) {
		// minio-go splits a file of this size unless it is told not to.
		file := Must(os.Open(v.File))
		defer file.Close()
		options := headers(v)
		options.DisableMultipart = true
		_, err := client.Client.PutObject(always, v.Bucket, v.Key, file, Must(file.Stat()).Size(), options)
		return nil, err
	},
	"put_stream": func(v Values) (Fields, error) {
		file := Must(os.Open(v.File))
		defer file.Close()
		_, err := client.Client.PutObject(always, v.Bucket, v.Key, Unseekable{Reader: file}, -1, minio.PutObjectOptions{})
		return nil, err
	},
	"put_many": func(v Values) (Fields, error) { return PutFolder(v, put) },
	"get": func(v Values) (Fields, error) {
		body, _, _, err := client.GetObject(always, v.Bucket, v.Key, read(v))
		if err != nil {
			return nil, err
		}
		defer body.Close()
		_, err = Must(os.Create(v.File)).ReadFrom(body)
		return nil, err
	},
	"head": func(v Values) (Fields, error) {
		got, err := client.StatObject(always, v.Bucket, v.Key, minio.StatObjectOptions{})
		if err != nil {
			return nil, err
		}
		metadata := map[string]string{}
		for name, value := range got.UserMetadata {
			metadata[strings.ToLower(name)] = value
		}
		return Fields{"size": got.Size, "etag": got.ETag, "last_modified": got.LastModified, "metadata": metadata,
			"content_type": got.ContentType, "cache_control": got.Metadata.Get("Cache-Control"),
			"content_disposition": got.Metadata.Get("Content-Disposition"),
			"content_language":    got.Metadata.Get("Content-Language")}, nil
	},
	"list": func(v Values) (Fields, error) {
		keys, prefixes := []string{}, []string{}
		options := minio.ListObjectsOptions{Prefix: v.Prefix, Recursive: v.Delimiter == "", MaxKeys: int(v.PageSize)}
		for object := range client.Client.ListObjects(always, v.Bucket, options) {
			if object.Err != nil {
				return nil, object.Err
			}
			// A common prefix comes back as an object that has only a name.
			if v.Delimiter != "" && strings.HasSuffix(object.Key, v.Delimiter) {
				prefixes = append(prefixes, object.Key)
			} else {
				keys = append(keys, object.Key)
			}
		}
		return Fields{"keys": keys, "prefixes": prefixes}, nil
	},

	"copy": func(v Values) (Fields, error) {
		target := minio.CopyDestOptions{Bucket: v.Bucket, Object: v.Key}
		if v.Replace != nil {
			target.ReplaceMetadata, target.ContentType = true, text(v.Replace.ContentType)
			target.UserMetadata = v.Replace.Metadata
		}
		_, err := client.Client.CopyObject(always, target, minio.CopySrcOptions{Bucket: v.Bucket, Object: v.SourceKey})
		return nil, err
	},
	"delete": func(v Values) (Fields, error) {
		return nil, client.RemoveObject(always, v.Bucket, v.Key, minio.RemoveObjectOptions{VersionID: text(v.VersionID)})
	},
	"delete_many": func(v Values) (Fields, error) {
		names := make(chan minio.ObjectInfo, len(v.Keys))
		for _, key := range v.Keys {
			names <- minio.ObjectInfo{Key: key}
		}
		close(names)
		deleted := []string{}
		for one := range client.RemoveObjectsWithResult(always, v.Bucket, names, minio.RemoveObjectsOptions{}) {
			if one.Err != nil {
				return nil, one.Err
			}
			deleted = append(deleted, one.ObjectName)
		}
		return Fields{"deleted": deleted}, nil
	},

	"create_upload": func(v Values) (Fields, error) {
		id, err := client.NewMultipartUpload(always, v.Bucket, v.Key, headers(v))
		return Fields{"upload_id": id}, err
	},
	"upload_part": func(v Values) (Fields, error) {
		body := Must(os.ReadFile(v.File))
		got, err := client.PutObjectPart(always, v.Bucket, v.Key, v.UploadID, int(v.Part), bytes.NewReader(body),
			int64(len(body)), minio.PutObjectPartOptions{})
		return Fields{"etag": got.ETag}, err
	},
	"list_parts": func(v Values) (Fields, error) {
		got, err := client.ListObjectParts(always, v.Bucket, v.Key, v.UploadID, 0, 1000)
		parts := []Part{}
		for _, part := range got.ObjectParts {
			parts = append(parts, Part{Part: int32(part.PartNumber), ETag: part.ETag, Size: part.Size})
		}
		return Fields{"parts": parts}, err
	},
	"complete_upload": func(v Values) (Fields, error) {
		done := []minio.CompletePart{}
		for _, part := range v.Parts {
			done = append(done, minio.CompletePart{PartNumber: int(part.Part), ETag: part.ETag})
		}
		got, err := client.CompleteMultipartUpload(always, v.Bucket, v.Key, v.UploadID, done, minio.PutObjectOptions{})
		return Fields{"etag": got.ETag}, err
	},
	"abort_upload": func(v Values) (Fields, error) {
		return nil, client.AbortMultipartUpload(always, v.Bucket, v.Key, v.UploadID)
	},
	"list_uploads": func(v Values) (Fields, error) {
		got, err := client.ListMultipartUploads(always, v.Bucket, "", "", "", "", 1000)
		uploads := []Fields{}
		for _, one := range got.Uploads {
			uploads = append(uploads, Fields{"key": one.Key, "upload_id": one.UploadID})
		}
		return Fields{"uploads": uploads}, err
	},

	"presign": func(v Values) (Fields, error) {
		address, err := client.Presign(always, v.Method, v.Bucket, v.Key, time.Duration(v.Expires)*time.Second, nil)
		if err != nil {
			return nil, err
		}
		return Fields{"url": address.String()}, nil
	},
	"enable_versioning": func(v Values) (Fields, error) { return nil, client.EnableVersioning(always, v.Bucket) },
	"list_versions": func(v Values) (Fields, error) {
		versions, markers := []Fields{}, []Fields{}
		for one := range client.Client.ListObjects(always, v.Bucket, minio.ListObjectsOptions{WithVersions: true, Recursive: true}) {
			if one.Err != nil {
				return nil, one.Err
			}
			told := Fields{"key": one.Key, "version_id": one.VersionID, "latest": one.IsLatest}
			if one.IsDeleteMarker {
				markers = append(markers, told)
			} else {
				versions = append(versions, told)
			}
		}
		return Fields{"versions": versions, "markers": markers}, nil
	},
	"put_tags": func(v Values) (Fields, error) {
		set, err := tags.NewTags(v.Tags, true)
		if err != nil {
			return nil, err
		}
		return nil, client.PutObjectTagging(always, v.Bucket, v.Key, set, minio.PutObjectTaggingOptions{})
	},
	"get_tags": func(v Values) (Fields, error) {
		got, err := client.GetObjectTagging(always, v.Bucket, v.Key, minio.GetObjectTaggingOptions{})
		if err != nil {
			return nil, err
		}
		return Fields{"tags": got.ToMap()}, nil
	},

	"helper_upload": func(v Values) (Fields, error) {
		_, err := client.FPutObject(always, v.Bucket, v.Key, v.File, minio.PutObjectOptions{})
		return nil, err
	},
	"helper_download": func(v Values) (Fields, error) {
		return nil, client.FGetObject(always, v.Bucket, v.Key, v.File, minio.GetObjectOptions{})
	},
	"helper_copy": func(v Values) (Fields, error) {
		_, err := client.ComposeObject(always, minio.CopyDestOptions{Bucket: v.Bucket, Object: v.Key},
			minio.CopySrcOptions{Bucket: v.Bucket, Object: v.SourceKey})
		return nil, err
	},
}

func main() {
	Serve(operations, func(err error) Refusal {
		answer := minio.ToErrorResponse(err)
		return Refusal{Code: answer.Code, Status: answer.StatusCode}
	})
}
