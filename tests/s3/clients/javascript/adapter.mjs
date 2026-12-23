import { createReadStream, createWriteStream, readFileSync } from 'node:fs'
import { PassThrough } from 'node:stream'
import { pipeline } from 'node:stream/promises'
import * as aws from '@aws-sdk/client-s3'
import { Upload } from '@aws-sdk/lib-storage'
import { getSignedUrl } from '@aws-sdk/s3-request-presigner'
import { putFolder, serve, version } from '../child.mjs'

const s3 = new aws.S3Client()

const names = {
  content_type: 'ContentType', cache_control: 'CacheControl', content_disposition: 'ContentDisposition',
  content_language: 'ContentLanguage', metadata: 'Metadata', if_none_match: 'IfNoneMatch', if_match: 'IfMatch',
  range: 'Range', version_id: 'VersionId', checksum_sha256: 'ChecksumSHA256',
}
const named = (values) => Object.fromEntries(Object.entries(values).map(([name, value]) => [names[name], value]))
const versions = (list = []) => list.map((one) => ({ key: one.Key, version_id: one.VersionId, latest: one.IsLatest }))

async function put({ bucket, key, body, file, ...headers }) {
  const got = await s3.send(new aws.PutObjectCommand({ Bucket: bucket, Key: key, Body: body, ...named(headers) }))
  return { etag: got.ETag, version_id: got.VersionId }
}

const upload = (Body, { bucket, key }) => new Upload({ client: s3, params: { Bucket: bucket, Key: key, Body } }).done()

const operations = {
  version: () => version('@aws-sdk/client-s3'),
  // The SDK adds the location constraint itself when its region is not us-east-1.
  create_bucket: ({ bucket }) => s3.send(new aws.CreateBucketCommand({ Bucket: bucket })),
  head_bucket: ({ bucket }) => s3.send(new aws.HeadBucketCommand({ Bucket: bucket })),
  list_buckets: async () => ({ buckets: (await s3.send(new aws.ListBucketsCommand())).Buckets.map((one) => one.Name) }),
  bucket_location: async ({ bucket }) => ({ region: (await s3.send(new aws.GetBucketLocationCommand({ Bucket: bucket }))).LocationConstraint }),
  delete_bucket: ({ bucket }) => s3.send(new aws.DeleteBucketCommand({ Bucket: bucket })),
  put: (values) => put({ ...values, body: readFileSync(values.file) }),
  put_file: (values) => put({ ...values, body: createReadStream(values.file) }),
  put_stream: (values) => upload(createReadStream(values.file).pipe(new PassThrough()), values),
  put_many: (values) => putFolder(values, put),
  async get({ bucket, key, file, ...headers }) {
    const got = await s3.send(new aws.GetObjectCommand({ Bucket: bucket, Key: key, ...named(headers) }))
    await pipeline(got.Body, createWriteStream(file))
  },
  async head({ bucket, key }) {
    const got = await s3.send(new aws.HeadObjectCommand({ Bucket: bucket, Key: key }))
    const known = Object.fromEntries(Object.entries(names).map(([name, theirs]) => [name, got[theirs]]))
    return { ...known, size: got.ContentLength, etag: got.ETag, last_modified: got.LastModified }
  },
  async list({ bucket, prefix, delimiter, page_size: pageSize }) {
    const keys = [], prefixes = []
    for await (const page of aws.paginateListObjectsV2({ client: s3, pageSize }, { Bucket: bucket, Prefix: prefix, Delimiter: delimiter })) {
      keys.push(...(page.Contents ?? []).map((one) => one.Key))
      prefixes.push(...(page.CommonPrefixes ?? []).map((one) => one.Prefix))
    }
    return { keys, prefixes }
  },
  copy({ bucket, key, source_key: source, replace }) {
    const extra = replace ? { MetadataDirective: 'REPLACE', ...named(replace) } : {}
    return s3.send(new aws.CopyObjectCommand({ Bucket: bucket, Key: key, CopySource: encodeURIComponent(`${bucket}/${source}`), ...extra }))
  },
  async delete({ bucket, key, ...version }) {
    const got = await s3.send(new aws.DeleteObjectCommand({ Bucket: bucket, Key: key, ...named(version) }))
    return { delete_marker: got.DeleteMarker, version_id: got.VersionId }
  },
  async delete_many({ bucket, keys }) {
    const Delete = { Objects: keys.map((Key) => ({ Key })) }
    const got = await s3.send(new aws.DeleteObjectsCommand({ Bucket: bucket, Delete }))
    return { deleted: (got.Deleted ?? []).map((one) => one.Key) }
  },
  async create_upload({ bucket, key, ...headers }) {
    const got = await s3.send(new aws.CreateMultipartUploadCommand({ Bucket: bucket, Key: key, ...named(headers) }))
    return { upload_id: got.UploadId }
  },
  async upload_part({ bucket, key, upload_id: UploadId, part, file }) {
    const got = await s3.send(new aws.UploadPartCommand({ Bucket: bucket, Key: key, UploadId, PartNumber: part, Body: readFileSync(file) }))
    return { etag: got.ETag }
  },
  async list_parts({ bucket, key, upload_id: UploadId }) {
    const got = await s3.send(new aws.ListPartsCommand({ Bucket: bucket, Key: key, UploadId }))
    return { parts: got.Parts.map((one) => ({ part: one.PartNumber, etag: one.ETag, size: one.Size })) }
  },
  async complete_upload({ bucket, key, upload_id: UploadId, parts }) {
    const MultipartUpload = { Parts: parts.map((one) => ({ PartNumber: one.part, ETag: one.etag })) }
    const got = await s3.send(new aws.CompleteMultipartUploadCommand({ Bucket: bucket, Key: key, UploadId, MultipartUpload }))
    return { etag: got.ETag }
  },
  abort_upload: ({ bucket, key, upload_id: UploadId }) =>
    s3.send(new aws.AbortMultipartUploadCommand({ Bucket: bucket, Key: key, UploadId })),
  async list_uploads({ bucket }) {
    const got = await s3.send(new aws.ListMultipartUploadsCommand({ Bucket: bucket }))
    return { uploads: (got.Uploads ?? []).map((one) => ({ key: one.Key, upload_id: one.UploadId })) }
  },
  async presign({ method, bucket, key, expires: expiresIn }) {
    const Command = { GET: aws.GetObjectCommand, PUT: aws.PutObjectCommand }[method]
    return { url: await getSignedUrl(s3, new Command({ Bucket: bucket, Key: key }), { expiresIn }) }
  },
  enable_versioning: ({ bucket }) =>
    s3.send(new aws.PutBucketVersioningCommand({ Bucket: bucket, VersioningConfiguration: { Status: 'Enabled' } })),
  async list_versions({ bucket }) {
    const got = await s3.send(new aws.ListObjectVersionsCommand({ Bucket: bucket }))
    return { versions: versions(got.Versions), markers: versions(got.DeleteMarkers) }
  },
  put_tags({ bucket, key, tags }) {
    const TagSet = Object.entries(tags).map(([Key, Value]) => ({ Key, Value }))
    return s3.send(new aws.PutObjectTaggingCommand({ Bucket: bucket, Key: key, Tagging: { TagSet } }))
  },
  async get_tags({ bucket, key }) {
    const got = await s3.send(new aws.GetObjectTaggingCommand({ Bucket: bucket, Key: key }))
    return { tags: Object.fromEntries(got.TagSet.map((one) => [one.Key, one.Value])) }
  },
  helper_upload: (values) => upload(createReadStream(values.file), values),
}

const quiet = (operation) => async (values) => {
  const got = await operation(values)
  return got?.$metadata ? {} : got
}

await serve(Object.fromEntries(Object.entries(operations).map(([name, one]) => [name, quiet(one)])), (error) => {
  const status = error.$metadata?.httpStatusCode
  return { code: status && error.name, status }
})
