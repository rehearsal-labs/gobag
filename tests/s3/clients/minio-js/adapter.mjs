import { createReadStream, createWriteStream, readFileSync } from 'node:fs'
import { PassThrough } from 'node:stream'
import { pipeline } from 'node:stream/promises'
import { Client, CopyDestinationOptions, CopySourceOptions } from 'minio'
import { putFolder, serve, version } from '../child.mjs'

// minio-js takes a host and a port, not an address, and reads nothing from the environment.
const address = new URL(process.env.AWS_ENDPOINT_URL_S3)
const s3 = new Client({
  endPoint: address.hostname,
  port: Number(address.port),
  useSSL: address.protocol === 'https:',
  accessKey: process.env.AWS_ACCESS_KEY_ID,
  secretKey: process.env.AWS_SECRET_ACCESS_KEY,
})

const names = {
  content_type: 'Content-Type', cache_control: 'Cache-Control', content_disposition: 'Content-Disposition',
  content_language: 'Content-Language', if_none_match: 'If-None-Match',
}
const headersOf = ({ metadata, ...values }) => ({
  ...metadata,
  ...Object.fromEntries(Object.entries(names).filter(([name]) => values[name]).map(([name, theirs]) => [theirs, values[name]])),
})
const collect = async (stream) => {
  const all = []
  for await (const one of stream) all.push(one)
  return all
}

async function put({ bucket, key, body, size, ...headers }) {
  const got = await s3.putObject(bucket, key, body, size, headersOf(headers))
  return { etag: got.etag, version_id: got.versionId }
}

const operations = {
  version: () => version('minio'),
  create_bucket: ({ bucket }) => s3.makeBucket(bucket, process.env.AWS_REGION),
  async head_bucket({ bucket }) {
    if (!(await s3.bucketExists(bucket))) throw Object.assign(new Error('not found'), { statusCode: 404 })
  },
  list_buckets: async () => ({ buckets: (await s3.listBuckets()).map((one) => one.name) }),
  bucket_location: async ({ bucket }) => ({ region: await s3.getBucketRegionAsync(bucket) }),
  delete_bucket: ({ bucket }) => s3.removeBucket(bucket),
  put: (values) => put({ ...values, body: readFileSync(values.file) }),
  put_file: (values) => put({ ...values, body: createReadStream(values.file), size: readFileSync(values.file).length }),
  put_stream: (values) => put({ ...values, body: createReadStream(values.file).pipe(new PassThrough()) }),
  put_many: (values) => putFolder(values, put),
  async get({ bucket, key, file, range, version_id: versionId }) {
    const options = versionId ? { versionId } : {}
    const [, from, to] = range?.match(/^bytes=(\d+)-(\d+)$/) ?? []
    const body = range
      ? await s3.getPartialObject(bucket, key, Number(from), to - from + 1, options)
      : await s3.getObject(bucket, key, options)
    await pipeline(body, createWriteStream(file))
  },
  async head({ bucket, key }) {
    const got = await s3.statObject(bucket, key)
    const known = Object.fromEntries(Object.entries(names).map(([name, theirs]) => [name, got.metaData[theirs.toLowerCase()]]))
    return { ...known, metadata: got.metaData, size: got.size, etag: got.etag, last_modified: got.lastModified }
  },
  async list({ bucket, prefix, delimiter }) {
    const found = await collect(s3.listObjectsV2(bucket, prefix, !delimiter))
    return { keys: found.filter((one) => one.name).map((one) => one.name), prefixes: found.filter((one) => one.prefix).map((one) => one.prefix) }
  },
  copy({ bucket, key, source_key: Object, replace }) {
    const extra = replace && { MetadataDirective: 'REPLACE', UserMetadata: replace.metadata, Headers: { 'Content-Type': replace.content_type } }
    return s3.copyObject(new CopySourceOptions({ Bucket: bucket, Object }), new CopyDestinationOptions({ Bucket: bucket, Object: key, ...extra }))
  },
  delete: ({ bucket, key, version_id: versionId }) => s3.removeObject(bucket, key, { versionId }),
  async delete_many({ bucket, keys }) {
    // minio-js asks for a quiet answer, so it knows only the keys that failed.
    const failed = (await s3.removeObjects(bucket, keys)).filter(Boolean).map((one) => one.Key)
    return { deleted: keys.filter((key) => !failed.includes(key)) }
  },
  create_upload: async ({ bucket, key, ...headers }) => ({ upload_id: await s3.initiateNewMultipartUpload(bucket, key, prefixed(headers)) }),
  async upload_part({ bucket, key, upload_id: uploadID, part: partNumber, file }) {
    const body = readFileSync(file)
    return s3.uploadPart({ bucketName: bucket, objectName: key, uploadID, partNumber, headers: { 'Content-Length': body.length } }, body)
  },
  async list_parts({ bucket, key, upload_id: id }) {
    return { parts: await s3.listParts(bucket, key, id) }
  },
  complete_upload: ({ bucket, key, upload_id: id, parts }) => s3.completeMultipartUpload(bucket, key, id, parts),
  abort_upload: ({ bucket, key, upload_id: id }) => s3.abortMultipartUpload(bucket, key, id),
  async list_uploads({ bucket }) {
    const got = await collect(s3.listIncompleteUploads(bucket, '', true))
    return { uploads: got.map((one) => ({ key: one.key, upload_id: one.uploadId })) }
  },
  presign: async ({ method, bucket, key, expires }) => ({ url: await s3.presignedUrl(method, bucket, key, expires) }),
  enable_versioning: ({ bucket }) => s3.setBucketVersioning(bucket, { Status: 'Enabled' }),
  async list_versions({ bucket }) {
    const got = await collect(s3.listObjects(bucket, '', true, { IncludeVersion: true }))
    const told = (marker) => got.filter((one) => Boolean(one.isDeleteMarker) === marker)
      .map((one) => ({ key: one.name, version_id: one.versionId, latest: one.isLatest }))
    return { versions: told(false), markers: told(true) }
  },
  put_tags: ({ bucket, key, tags }) => s3.setObjectTagging(bucket, key, tags),
  async get_tags({ bucket, key }) {
    const got = await s3.getObjectTagging(bucket, key)
    return { tags: Object.fromEntries(got.map((one) => [one.Key, one.Value])) }
  },
  helper_upload: ({ bucket, key, file }) => s3.fPutObject(bucket, key, file),
  helper_download: ({ bucket, key, file }) => s3.fGetObject(bucket, key, file),
  helper_copy: ({ bucket, key, source_key: Object }) =>
    s3.composeObject(new CopyDestinationOptions({ Bucket: bucket, Object: key }), [new CopySourceOptions({ Bucket: bucket, Object })]),
}

// The low-level call takes ready-made headers.
function prefixed({ metadata, ...headers }) {
  return headersOf({ ...headers, metadata: Object.fromEntries(Object.entries(metadata ?? {}).map(([name, value]) => [`x-amz-meta-${name}`, value])) })
}

// An answer without a body, as after HEAD, gives only the code NotFound.
await serve(operations, ({ code, statusCode }) => ({ code, status: statusCode ?? (code === 'NotFound' ? 404 : undefined) }))
