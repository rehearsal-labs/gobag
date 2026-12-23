// The story's operations with the AWS SDK for Go v2 in its default configuration.
package main

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	. "gobag.test/s3/clients/go/child"
)

var (
	always   = context.Background()
	settings = Must(config.LoadDefaultConfig(always))
	client   = s3.NewFromConfig(settings)
)

func putInput(v Values) *s3.PutObjectInput {
	return &s3.PutObjectInput{Bucket: &v.Bucket, Key: &v.Key, ContentType: v.ContentType, CacheControl: v.CacheControl,
		ContentDisposition: v.ContentDisposition, ContentLanguage: v.ContentLanguage, Metadata: v.Metadata,
		IfNoneMatch: v.IfNoneMatch, IfMatch: v.IfMatch, ChecksumSHA256: v.ChecksumSHA256}
}

func put(v Values) (Fields, error) {
	input := putInput(v)
	input.Body = bytes.NewReader(Must(os.ReadFile(v.File)))
	got, err := client.PutObject(always, input)
	if err != nil {
		return nil, err
	}
	return Fields{"etag": got.ETag, "version_id": got.VersionId}, nil
}

func objects(names []string) (found []types.ObjectIdentifier) {
	for _, name := range names {
		found = append(found, types.ObjectIdentifier{Key: aws.String(name)})
	}
	return found
}

var operations = map[string]func(Values) (Fields, error){
	"version": func(Values) (Fields, error) { return Version("github.com/aws/aws-sdk-go-v2/service/s3") },

	"create_bucket": func(v Values) (Fields, error) {
		input := &s3.CreateBucketInput{Bucket: &v.Bucket}
		if settings.Region != "us-east-1" {
			input.CreateBucketConfiguration = &types.CreateBucketConfiguration{
				LocationConstraint: types.BucketLocationConstraint(settings.Region)}
		}
		_, err := client.CreateBucket(always, input)
		return nil, err
	},
	"head_bucket": func(v Values) (Fields, error) {
		_, err := client.HeadBucket(always, &s3.HeadBucketInput{Bucket: &v.Bucket})
		return nil, err
	},
	"list_buckets": func(Values) (Fields, error) {
		got, err := client.ListBuckets(always, &s3.ListBucketsInput{})
		if err != nil {
			return nil, err
		}
		names := []string{}
		for _, bucket := range got.Buckets {
			names = append(names, *bucket.Name)
		}
		return Fields{"buckets": names}, nil
	},
	"bucket_location": func(v Values) (Fields, error) {
		got, err := client.GetBucketLocation(always, &s3.GetBucketLocationInput{Bucket: &v.Bucket})
		if err != nil {
			return nil, err
		}
		return Fields{"region": got.LocationConstraint}, nil
	},
	"delete_bucket": func(v Values) (Fields, error) {
		_, err := client.DeleteBucket(always, &s3.DeleteBucketInput{Bucket: &v.Bucket})
		return nil, err
	},

	"put": put,
	"put_file": func(v Values) (Fields, error) {
		file := Must(os.Open(v.File))
		defer file.Close()
		input := putInput(v)
		input.Body = file
		_, err := client.PutObject(always, input)
		return nil, err
	},
	"put_stream": func(v Values) (Fields, error) {
		file := Must(os.Open(v.File))
		defer file.Close()
		_, err := manager.NewUploader(client).Upload(always,
			&s3.PutObjectInput{Bucket: &v.Bucket, Key: &v.Key, Body: Unseekable{Reader: file}})
		return nil, err
	},
	"put_many": func(v Values) (Fields, error) { return PutFolder(v, put) },
	"get": func(v Values) (Fields, error) {
		got, err := client.GetObject(always, &s3.GetObjectInput{Bucket: &v.Bucket, Key: &v.Key, Range: v.Range,
			IfMatch: v.IfMatch, IfNoneMatch: v.IfNoneMatch, VersionId: v.VersionID})
		if err != nil {
			return nil, err
		}
		defer got.Body.Close()
		_, err = Must(os.Create(v.File)).ReadFrom(got.Body)
		return nil, err
	},
	"head": func(v Values) (Fields, error) {
		got, err := client.HeadObject(always, &s3.HeadObjectInput{Bucket: &v.Bucket, Key: &v.Key})
		if err != nil {
			return nil, err
		}
		return Fields{"size": got.ContentLength, "etag": got.ETag, "last_modified": got.LastModified,
			"content_type": got.ContentType, "cache_control": got.CacheControl, "metadata": got.Metadata,
			"content_disposition": got.ContentDisposition, "content_language": got.ContentLanguage}, nil
	},
	"list": func(v Values) (Fields, error) {
		input := &s3.ListObjectsV2Input{Bucket: &v.Bucket, Prefix: &v.Prefix, Delimiter: &v.Delimiter}
		pages := s3.NewListObjectsV2Paginator(client, input, func(options *s3.ListObjectsV2PaginatorOptions) {
			if v.PageSize > 0 {
				options.Limit = v.PageSize
			}
		})
		keys, prefixes := []string{}, []string{}
		for pages.HasMorePages() {
			page, err := pages.NextPage(always)
			if err != nil {
				return nil, err
			}
			for _, object := range page.Contents {
				keys = append(keys, *object.Key)
			}
			for _, prefix := range page.CommonPrefixes {
				prefixes = append(prefixes, *prefix.Prefix)
			}
		}
		return Fields{"keys": keys, "prefixes": prefixes}, nil
	},

	"copy": func(v Values) (Fields, error) {
		// S3 reads a plus sign here as a space, and PathEscape leaves it as it is.
		source := strings.ReplaceAll(url.PathEscape(v.Bucket+"/"+v.SourceKey), "+", "%2B")
		input := &s3.CopyObjectInput{Bucket: &v.Bucket, Key: &v.Key, CopySource: &source}
		if v.Replace != nil {
			input.MetadataDirective = types.MetadataDirectiveReplace
			input.ContentType, input.Metadata = v.Replace.ContentType, v.Replace.Metadata
		}
		_, err := client.CopyObject(always, input)
		return nil, err
	},
	"delete": func(v Values) (Fields, error) {
		got, err := client.DeleteObject(always, &s3.DeleteObjectInput{Bucket: &v.Bucket, Key: &v.Key, VersionId: v.VersionID})
		if err != nil {
			return nil, err
		}
		return Fields{"delete_marker": got.DeleteMarker, "version_id": got.VersionId}, nil
	},
	"delete_many": func(v Values) (Fields, error) {
		got, err := client.DeleteObjects(always, &s3.DeleteObjectsInput{Bucket: &v.Bucket,
			Delete: &types.Delete{Objects: objects(v.Keys)}})
		if err != nil {
			return nil, err
		}
		deleted := []string{}
		for _, one := range got.Deleted {
			deleted = append(deleted, *one.Key)
		}
		return Fields{"deleted": deleted}, nil
	},

	"create_upload": func(v Values) (Fields, error) {
		got, err := client.CreateMultipartUpload(always, &s3.CreateMultipartUploadInput{Bucket: &v.Bucket, Key: &v.Key,
			ContentType: v.ContentType, Metadata: v.Metadata})
		if err != nil {
			return nil, err
		}
		return Fields{"upload_id": got.UploadId}, nil
	},
	"upload_part": func(v Values) (Fields, error) {
		got, err := client.UploadPart(always, &s3.UploadPartInput{Bucket: &v.Bucket, Key: &v.Key, UploadId: &v.UploadID,
			PartNumber: &v.Part, Body: bytes.NewReader(Must(os.ReadFile(v.File)))})
		if err != nil {
			return nil, err
		}
		return Fields{"etag": got.ETag}, nil
	},
	"list_parts": func(v Values) (Fields, error) {
		got, err := client.ListParts(always, &s3.ListPartsInput{Bucket: &v.Bucket, Key: &v.Key, UploadId: &v.UploadID})
		if err != nil {
			return nil, err
		}
		parts := []Part{}
		for _, part := range got.Parts {
			parts = append(parts, Part{Part: *part.PartNumber, ETag: *part.ETag, Size: *part.Size})
		}
		return Fields{"parts": parts}, nil
	},
	"complete_upload": func(v Values) (Fields, error) {
		done := &types.CompletedMultipartUpload{}
		for _, part := range v.Parts {
			done.Parts = append(done.Parts, types.CompletedPart{PartNumber: aws.Int32(part.Part), ETag: aws.String(part.ETag)})
		}
		got, err := client.CompleteMultipartUpload(always, &s3.CompleteMultipartUploadInput{Bucket: &v.Bucket, Key: &v.Key,
			UploadId: &v.UploadID, MultipartUpload: done})
		if err != nil {
			return nil, err
		}
		return Fields{"etag": got.ETag}, nil
	},
	"abort_upload": func(v Values) (Fields, error) {
		_, err := client.AbortMultipartUpload(always, &s3.AbortMultipartUploadInput{Bucket: &v.Bucket, Key: &v.Key, UploadId: &v.UploadID})
		return nil, err
	},
	"list_uploads": func(v Values) (Fields, error) {
		got, err := client.ListMultipartUploads(always, &s3.ListMultipartUploadsInput{Bucket: &v.Bucket})
		if err != nil {
			return nil, err
		}
		uploads := []Fields{}
		for _, one := range got.Uploads {
			uploads = append(uploads, Fields{"key": one.Key, "upload_id": one.UploadId})
		}
		return Fields{"uploads": uploads}, nil
	},

	"presign": func(v Values) (Fields, error) {
		presigner := s3.NewPresignClient(client, s3.WithPresignExpires(time.Duration(v.Expires)*time.Second))
		if v.Method == "PUT" {
			got, err := presigner.PresignPutObject(always, &s3.PutObjectInput{Bucket: &v.Bucket, Key: &v.Key})
			if err != nil {
				return nil, err
			}
			return Fields{"url": got.URL}, nil
		}
		got, err := presigner.PresignGetObject(always, &s3.GetObjectInput{Bucket: &v.Bucket, Key: &v.Key})
		if err != nil {
			return nil, err
		}
		return Fields{"url": got.URL}, nil
	},
	"enable_versioning": func(v Values) (Fields, error) {
		_, err := client.PutBucketVersioning(always, &s3.PutBucketVersioningInput{Bucket: &v.Bucket,
			VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}})
		return nil, err
	},
	"list_versions": func(v Values) (Fields, error) {
		got, err := client.ListObjectVersions(always, &s3.ListObjectVersionsInput{Bucket: &v.Bucket})
		if err != nil {
			return nil, err
		}
		versions, markers := []Fields{}, []Fields{}
		for _, one := range got.Versions {
			versions = append(versions, Fields{"key": one.Key, "version_id": one.VersionId, "latest": one.IsLatest})
		}
		for _, one := range got.DeleteMarkers {
			markers = append(markers, Fields{"key": one.Key, "version_id": one.VersionId, "latest": one.IsLatest})
		}
		return Fields{"versions": versions, "markers": markers}, nil
	},
	"put_tags": func(v Values) (Fields, error) {
		tagging := &types.Tagging{}
		for name, value := range v.Tags {
			tagging.TagSet = append(tagging.TagSet, types.Tag{Key: aws.String(name), Value: aws.String(value)})
		}
		_, err := client.PutObjectTagging(always, &s3.PutObjectTaggingInput{Bucket: &v.Bucket, Key: &v.Key, Tagging: tagging})
		return nil, err
	},
	"get_tags": func(v Values) (Fields, error) {
		got, err := client.GetObjectTagging(always, &s3.GetObjectTaggingInput{Bucket: &v.Bucket, Key: &v.Key})
		if err != nil {
			return nil, err
		}
		tags := map[string]string{}
		for _, tag := range got.TagSet {
			tags[*tag.Key] = *tag.Value
		}
		return Fields{"tags": tags}, nil
	},

	"helper_upload": func(v Values) (Fields, error) {
		file := Must(os.Open(v.File))
		defer file.Close()
		_, err := transfermanager.New(client).UploadObject(always,
			&transfermanager.UploadObjectInput{Bucket: &v.Bucket, Key: &v.Key, Body: file})
		return nil, err
	},
	"helper_download": func(v Values) (Fields, error) {
		file := Must(os.Create(v.File))
		defer file.Close()
		_, err := transfermanager.New(client).DownloadObject(always,
			&transfermanager.DownloadObjectInput{Bucket: &v.Bucket, Key: &v.Key, WriterAt: file})
		return nil, err
	},
}

func main() {
	Serve(operations, func(err error) (told Refusal) {
		var api smithy.APIError
		if errors.As(err, &api) {
			told.Code = api.ErrorCode()
		}
		var answer *awshttp.ResponseError
		if errors.As(err, &answer) {
			told.Status = answer.HTTPStatusCode()
		}
		return told
	})
}
